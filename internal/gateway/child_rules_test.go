package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
)

func init() {
	// a type whose commands run only in child sessions
	connector.Register(connector.Type{Name: "cagey", NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"cagey.connect", "cagey.exec", "cagey.shell"},
		Kinds: []connector.Kind{connector.KindHTTP}, Recorded: []connector.Kind{connector.KindHTTP}, RecordFormat: connector.RecordQuerylog})
	RegisterConnector(cageyConn{sessionConn{webConn: webConn{h: theWebHandler}}})
}

type cageyConn struct{ sessionConn }

func (cageyConn) Type() string { return "cagey" }

// rules of a "cagey" resource, as the server compiles them.
const (
	cageyAll  = `@id("binding:b") permit (principal == Werbot::User::"u1", action, resource);` + "\n"
	cageyDeny = `@id("command:d") @message("no removals")
forbid (principal, action in [Werbot::Action::"cagey.exec"], resource) when { context.classes.containsAny(["destructive"]) };` + "\n"
	cageyAsk = `@id("command:a") @obligation("approval")
forbid (principal, action in [Werbot::Action::"cagey.exec"], resource) when { context.classes.containsAny(["write"]) } unless { context.approval_granted };` + "\n"
	cageyAskRead = `@id("command:s") @obligation("approval")
forbid (principal, action in [Werbot::Action::"cagey.exec"], resource) when { context.classes.containsAny(["read"]) } unless { context.approval_granted };` + "\n"
	cageyConsole = `@id("terminal:c") @obligation("console")
forbid (principal, action in [Werbot::Action::"cagey.shell"], resource) unless { context.console };` + "\n"
	cageyNoShell = `@id("terminal:d")
forbid (principal, action in [Werbot::Action::"cagey.shell"], resource);` + "\n"
	cageyNoRead = `@id("command:r")
forbid (principal, action in [Werbot::Action::"cagey.exec"], resource) when { context.classes.containsAny(["read"]) };` + "\n"
)

// cageyEnv is a childEnv whose parent is on a "cagey" resource under policies; its
// approvals stay pending for 5 minutes.
type cageyEnv struct {
	*childEnv
	asked *fakeApprovals
}

func newCageyEnv(t *testing.T, policies string, rules ...*gatewayv1.PathRule) *cageyEnv {
	t.Helper()
	env := newHTTPEnv(t)
	e := &cageyEnv{asked: &fakeApprovals{ttl: 5 * time.Minute, statuses: []string{"pending"}}}
	e.childEnv = &childEnv{httpEnv: env} // for rule
	e.rule(t, "v1", policies, rules...)
	env.f.with(func(f *fakeControl) { f.approvals = e.asked })
	e.childEnv = serveParent(t, env, cageyConn{sessionConn{webConn{h: theWebHandler}, make(chan *Session, 1)}})
	return e
}

// rule replaces the snapshot by version v with policies and path rules.
func (e *cageyEnv) rule(t *testing.T, v, policies string, rules ...*gatewayv1.PathRule) {
	t.Helper()
	s := testSnapshot(t, e.m, cageyAll+policies, nil, res{"rweb", "web", "cagey"})
	s.Version, s.PathRules = v, rules
	p, err := CompilePolicy(s)
	require.NoError(t, err)
	e.f.setPolicy(p)
}

// open opens a child of kind that runs command.
func (e *cageyEnv) open(ctx context.Context, kind Kind, command string, out *syncBuffer) (*Session, func(error), error) {
	r := ChildRequest{Kind: kind, Target: "a/b/c", Command: command, Approval: "in a/b/c: " + command}
	if out != nil {
		r.Stdout = out
		if kind == KindExec {
			r.Stdout, r.Stderr = &syncBuffer{}, out
		}
	}
	_, s, end, err := e.parent.Child(ctx, r)
	return s, end, err
}

// runs checks that command runs in a child of kind.
func (e *cageyEnv) runs(t *testing.T, kind Kind, command string) {
	t.Helper()
	_, end, err := e.open(t.Context(), kind, command, nil)
	require.NoError(t, err, command)
	end(nil)
}

// refuses checks that command starts nothing and asks nobody.
func (e *cageyEnv) refuses(t *testing.T, kind Kind, command string, want error) {
	t.Helper()
	started, asked := len(e.ctl.childStarts()), len(e.asked.asks())
	_, _, err := e.open(t.Context(), kind, command, nil)
	require.ErrorIs(t, err, want, command)
	require.Len(t, e.ctl.childStarts(), started, command)
	require.Len(t, e.asked.asks(), asked, "%s: an approver was asked", command)
}

func (a *fakeApprovals) asks() []approvalRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]approvalRequest(nil), a.requests...)
}

// A command rule holds for a command in a child session, with its message.
func TestChildCommandRule(t *testing.T) {
	e := newCageyEnv(t, cageyDeny)
	e.runs(t, KindExec, "ls /srv")
	e.refuses(t, KindExec, "rm -rf /srv", ErrDenied)
	_, _, err := e.open(t.Context(), KindExec, "rm -rf /srv", nil)
	require.EqualError(t, err, "Command denied: no removals")
	e.refuses(t, KindTerminal, "rm -rf /srv", ErrDenied)
	e.runs(t, KindExec, "echo 'rm -rf /srv'")

	for _, kind := range []Kind{KindExec, KindTerminal} { // it has no command to know
		e.runs(t, kind, "attach")
	}
	e.rule(t, "v2", strings.ReplaceAll(cageyDeny, "destructive", "opaque"))
	for _, kind := range []Kind{KindExec, KindTerminal} {
		e.refuses(t, kind, "attach", ErrDenied)
		e.runs(t, kind, "ls /srv")
	}
}

// A terminal rule closes a terminal with a command, before its approver is asked;
// the same command without one is for the command rules.
func TestChildTerminalRule(t *testing.T) {
	for name, rule := range map[string]string{"deny": cageyNoShell, "console": cageyConsole} {
		t.Run(name, func(t *testing.T) {
			e := newCageyEnv(t, "")
			e.runs(t, KindTerminal, "sh")
			e.runs(t, KindTerminal, "attach")
			e.rule(t, "v2", rule+cageyAsk)
			e.refuses(t, KindTerminal, "sh", ErrShellDenied)
			e.refuses(t, KindTerminal, "attach", ErrShellDenied)
			e.refuses(t, KindTerminal, "touch /srv/a", ErrShellDenied) // it would need an approval
			e.runs(t, KindExec, "sh")
		})
	}
}

// Nobody knows the home and the working folder of the command: a path that depends on
// them meets every path rule of its access, when it opens and when it is decided again.
func TestChildPathRules(t *testing.T) {
	for _, effect := range []string{"deny", "only", "approval"} {
		t.Run(effect, func(t *testing.T) {
			m := newIDs()
			rule, text := pathRule(m, "p", effect, "", "/srv/**")
			text = strings.ReplaceAll(text, execActions, `Werbot::Action::"cagey.exec"`)
			e := newCageyEnv(t, text, rule)
			inside, outside := "cat /srv/a", "cat /etc/a"
			free, held := outside, inside
			if effect == "only" {
				free, held = inside, outside
			}
			e.runs(t, KindExec, free)
			for _, command := range []string{held, "cat a", "cat ~/a", "cat ../a", "ls", "curl -o a http://localhost/", "sh -c 'cd && cat a'"} {
				req := AccessRequest{User: e.f.user, Resource: e.parent.Resource, IP: e.parent.ClientIP, Kind: KindExec, Action: "cagey.exec", Command: command}
				if effect != "approval" {
					e.refuses(t, KindExec, command, ErrDenied)
					assert.False(t, commandAllowed(e.f.Policy(), req, KindExec), "%s: the sweeper", command)
					continue
				}
				_, _, err := e.openBriefly(t, command)
				require.Error(t, err, command)
				assert.Equal(t, "in a/b/c: "+command, e.lastAsked(t).Command)
				assert.True(t, commandAllowed(e.f.Policy(), req, KindExec), "%s: the sweeper", command)
			}
		})
	}
}

// openBriefly opens command and leaves once its approvers are asked.
func (e *cageyEnv) openBriefly(t *testing.T, command string) (*Session, func(error), error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	before := len(e.asked.asks())
	go func() {
		for len(e.asked.asks()) == before && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	return e.open(ctx, KindExec, command, nil)
}

func (e *cageyEnv) lastAsked(t *testing.T) approvalRequest {
	t.Helper()
	asks := e.asked.asks()
	require.NotEmpty(t, asks)
	return asks[len(asks)-1]
}

// A new rule ends a running command as it ends an exec of any type: a deny does, one
// that asks for an approval does not; a new terminal rule ends a terminal only.
func TestChildRuleEndsCommand(t *testing.T) {
	for _, tc := range []struct {
		name, rule string
		kind       Kind
		ends       bool
	}{
		{"deny", cageyNoRead, KindExec, true},
		{"deny of another class", cageyDeny, KindExec, false},
		{"approval", cageyAskRead, KindExec, false},
		{"terminal rule", cageyNoShell, KindTerminal, true},
		{"console rule", cageyConsole, KindTerminal, true},
		{"terminal rule, no terminal", cageyNoShell, KindExec, false},
		{"deny in a terminal", cageyNoRead, KindTerminal, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCageyEnv(t, "")
			startSweeper(t, e.p)
			ctx, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: tc.kind, Command: "tail -f /var/log/x"})
			require.NoError(t, err)
			defer end(nil)
			e.rule(t, "v2", tc.rule)
			if !tc.ends {
				require.Eventually(t, func() bool { return e.decidedOn(s) == "v2" }, 5*time.Second, time.Millisecond)
				require.NoError(t, context.Cause(ctx))
				return
			}
			select {
			case <-ctx.Done():
				assert.Equal(t, causeRevoked, context.Cause(ctx))
			case <-time.After(5 * time.Second):
				t.Fatal("the command goes on")
			}
			assert.NoError(t, e.parentAlive(), "the parent goes on")
		})
	}
}

// decidedOn is the version of the snapshot the sweeper allowed s on last.
func (e *cageyEnv) decidedOn(s *Session) string {
	e.p.active.mu.Lock()
	defer e.p.active.mu.Unlock()
	if t := e.p.active.sessions[s.ID]; t != nil {
		return t.version
	}
	return ""
}

func (e *childEnv) parentAlive() error {
	select {
	case err := <-e.done:
		return err
	default:
		return nil
	}
}

// A front opens no command and no terminal on such a type: they run in a session of it.
func TestChildKindsNeedParent(t *testing.T) {
	e := newCageyEnv(t, "")
	for _, kind := range []Kind{KindExec, KindTerminal} {
		e.runs(t, kind, "id")
		started := len(e.ctl.childStarts())
		r := e.pipeEnv.req("web", kind)
		r.Command = "id"
		_, err := e.p.Open(t.Context(), r)
		require.ErrorIs(t, err, ErrUnsupportedKind, string(kind))
		require.Len(t, e.ctl.childStarts(), started)
	}
}
