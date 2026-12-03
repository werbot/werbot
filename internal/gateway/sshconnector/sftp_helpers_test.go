package sshconnector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// sftpEnv is an SFTP session of the connector to a target that serves
// OpenSSH sftp-server in home, with the hooks of a policy the test sets.
type sftpEnv struct {
	t      *testing.T
	home   string
	s      *gateway.Session
	rec    *eventRec
	notice *lockedBuffer
	exit   atomic.Int32
	user   net.Conn
	c      *sftptest.Client
	served <-chan error
	cancel context.CancelFunc

	mu      sync.Mutex
	policy  *gateway.Policy
	approve func(ctx context.Context, in gateway.ApprovalInput, notify func(id, url string, timeout time.Duration) error) error
}

// newSFTPEnv prepares a session to a target serving sftp-server in a new
// home, with policy (a binding of the user to everything plus cedar). The
// session starts with start.
func newSFTPEnv(t *testing.T, cedarText string, rules ...*gatewayv1.PathRule) *sftpEnv {
	t.Helper()
	sshtest.SFTPServer(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	tg := sshtest.StartTarget(t, "pw", nil, sshtest.SFTP(home))
	e := &sftpEnv{t: t, home: home, s: newSession(t, tg, gateway.KindExec), rec: &eventRec{}, notice: &lockedBuffer{}}
	e.exit.Store(-1)
	e.s.Recording = e.rec
	e.setPolicy(cedarText, rules...)
	return e
}

// start serves the session with h (the env's hooks when zero) and opens the client.
func (e *sftpEnv) start(h gateway.SessionHooks) {
	e.t.Helper()
	user, gw := net.Pipe()
	require.NoError(e.t, user.SetDeadline(time.Now().Add(2*waitFor)))
	// clearing the deadline stops its timers: armed, they start goroutines
	// when they fire, long after the test (net.Pipe's Close leaves them)
	e.t.Cleanup(func() { _ = user.SetDeadline(time.Time{}); _ = user.Close(); _ = gw.Close() })
	e.user = user
	e.s.Exec = &gateway.Exec{Command: connector.SFTPCommand, Stdin: gw, Stdout: gw, Stderr: e.notice,
		SetExitStatus: func(code int) { e.exit.Store(int32(code)) }} //nolint:gosec // test codes
	ctx, cancel := context.WithCancel(e.t.Context())
	e.cancel = cancel
	e.served = serve(gateway.WithHooks(ctx, h), e.s)
	c, err := sftptest.NewClient(user)
	require.NoError(e.t, err)
	e.c = c
}

// hooks are the session hooks of the env: its PDP, Snapshot and Approve.
func (e *sftpEnv) hooks() gateway.SessionHooks {
	return gateway.SessionHooks{
		PDP:      envPDP{e, e.current},
		Snapshot: func() gateway.SessionSnapshot { return e.pinned(e.current()) },
		Approve: func(ctx context.Context, in gateway.ApprovalInput, notify func(id, url string, timeout time.Duration) error) error {
			e.mu.Lock()
			approve := e.approve
			e.mu.Unlock()
			return approve(ctx, in, notify)
		},
	}
}

// end closes the client and returns the Serve result.
func (e *sftpEnv) end() error {
	e.t.Helper()
	_ = e.user.Close()
	return wait(e.t, e.served)
}

// setPolicy makes the snapshot the binding of the session's user to
// everything plus cedarText, with the path rules.
func (e *sftpEnv) setPolicy(cedarText string, rules ...*gatewayv1.PathRule) {
	e.t.Helper()
	uid := cedar.NewEntityUID("Werbot::Resource", cedar.String(e.s.Resource.ID.String()))
	ents, err := json.Marshal(cedar.EntityMap{uid: {UID: uid,
		Attributes: cedar.NewRecord(cedar.RecordMap{"name": cedar.String("target"), "type": cedar.String("ssh")})}})
	require.NoError(e.t, err)
	binding := fmt.Sprintf("@id(\"binding:b\")\npermit (principal == Werbot::User::%q, action, resource);\n", e.s.User.ID)
	p, err := gateway.CompilePolicy(&gatewayv1.Snapshot{Version: uuid.NewString(), EntitiesJson: ents,
		CedarPolicies: binding + cedarText, PathRules: rules})
	require.NoError(e.t, err)
	e.mu.Lock()
	e.policy = p
	e.mu.Unlock()
}

func (e *sftpEnv) current() *gateway.Policy {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.policy
}

// pinned is the env's PDP on snapshot pol.
func (e *sftpEnv) pinned(pol *gateway.Policy) envPDP {
	return envPDP{e, func() *gateway.Policy { return pol }}
}

// envPDP decides like the pipeline's session PDP on the snapshot policy
// returns: the session's user, resource and kind with the operation fields
// of a request.
type envPDP struct {
	e      *sftpEnv
	policy func() *gateway.Policy
}

func (p envPDP) with(r gateway.AccessRequest) gateway.AccessRequest {
	b := gateway.AccessRequest{User: p.e.s.User, Resource: p.e.s.Resource, IP: netip.MustParseAddr("127.0.0.1"), Kind: gateway.KindExec}
	b.Action, b.Command, b.Classes, b.ApprovalGranted = r.Action, r.Command, r.Classes, r.ApprovalGranted
	b.Paths, b.PathHits, b.PathOutside, b.SFTPOp = r.Paths, r.PathHits, r.PathOutside, r.SFTPOp
	return b
}

func (p envPDP) Decide(r gateway.AccessRequest) gateway.Decision {
	return p.policy().Decide(p.with(r))
}
func (p envPDP) Version() string { return p.policy().Version() }
func (p envPDP) QueryProfile(r gateway.AccessRequest) gateway.QueryProfile {
	return p.policy().QueryProfile(p.with(r))
}
func (p envPDP) PathEval(refs []shellclass.PathRef, home string, unresolved bool) (hits, outside []string) {
	return p.policy().PathEval(refs, home, unresolved)
}

// pathRule is a snapshot path rule on writes and its forbid on ssh.sftp as
// the server compiles it (internal/policy/compile_paths.go); the policy id
// is "path:<id>".
func pathRule(effect, message string, globs ...string) (*gatewayv1.PathRule, string) {
	id := uuid.NewString()
	when := fmt.Sprintf("context.path_hits.contains(%q)", id)
	if effect == shellclass.EffectOnly {
		when = fmt.Sprintf("principal is Werbot::User && context.path_outside.contains(%q)", id)
	}
	text := fmt.Sprintf("@id(\"path:%s\")\n@message(%q)\nforbid (principal, action in [Werbot::Action::\"ssh.sftp\"], resource)\nwhen { %s };\n",
		id, message, when)
	return &gatewayv1.PathRule{Id: id, Paths: globs, Access: string(shellclass.AccessWrite), Effect: effect}, text
}

// approveDestructive is a command rule asking for an approval of a destructive op.
const approveDestructive = `@id("command:c1")
@obligation("approval")
forbid (principal, action in [Werbot::Action::"ssh.sftp"], resource)
when { context.classes.containsAny(["destructive"]) }
unless { context.approval_granted };
`

// eventRec is a recording that keeps the stream (recSink) and the querylog lines.
type eventRec struct {
	recSink
	mem connectortest.MemRecording
}

func (r *eventRec) Event(e any) error { return r.mem.Event(e) }

// recLines are the querylog lines of rec as "<text> <classes> <decision> <policy ids> err=<error>".
func recLines(rec *eventRec) []string {
	var out []string
	for _, e := range rec.mem.Entries() {
		out = append(out, fmt.Sprintf("%s %v %s %v err=%s", e.Text, e.Classes, e.Decision, e.PolicyIDs, e.Error))
	}
	return out
}

// requireDenied checks that err is STATUS 3 (SSH_FX_PERMISSION_DENIED) with msg.
func requireDenied(t *testing.T, err error, msg string) {
	t.Helper()
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: msg}, err)
}

// hasLine reports whether a line starts with prefix.
func hasLine(lines []string, prefix string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

// statusCode is the STATUS code of err; 0 when err is no STATUS.
func statusCode(err error) uint32 {
	var se *sftptest.StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}
