//go:build compat

// Package compat runs the gateways of the previous minor release (N-1,
// COMPAT_FROM) against the server built from this tree, on the cluster stand
// of test/cluster: gw1 and gw2 use the release image, the servers and the
// web replicas werbot:cluster (`make compat`, compose project werbot-compat).
// Every test starts with begin and runs alone; a refusal is asserted by the
// client's answer and by session rows or server logs.
package compat

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/test/cluster"
)

const (
	target       = "target"                        // SSH resource of the stand bound to alice
	bobEmail     = "bob@example.com"               // admin: approves alice's commands
	writeCommand = "systemctl restart werbot-demo" // class write: waits for an approval under an approval rule
	settle       = 10 * time.Second                // readiness poll: a policy change reaches both gateways
	reportWait   = 15 * time.Second                // the gateway's session end reaches the database
	approvalWait = 10 * time.Second                // the waiting line of a command under an approval rule
	decisionWait = 5 * time.Second                 // a decision releases the waiting command
	pollEvery    = 200 * time.Millisecond
)

// gatewayPorts are the nginx ports in front of gw1 and gw2.
var gatewayPorts = map[string]int{"gw1": 2201, "gw2": 2202}

var (
	st      *cluster.Stand // the stand of this process; tests never run in parallel
	home    string         // alice's WERBOT_HOME: werbot login --device runs in the first begin
	bob     cluster.API    // bob's API on Edge (admin)
	release string         // version the N-1 gateways report: COMPAT_FROM without "v" (Ruling C12)
	setup   sync.Once
	ready   bool // setup finished
)

// begin restores the stand (Healthy) and, on the first call, adds bob as an
// admin and logs alice's CLI in to Edge with home.
func begin(t *testing.T) {
	t.Helper()
	st.Healthy(t)
	setup.Do(func() {
		bob = st.AddMember(t, bobEmail, werbotv1.Role_ROLE_ADMIN)
		st.Login(t, st.Edge, home, st.Edge.BaseURL)
		ready = true
	})
	if !ready {
		t.Fatal("compat setup failed in an earlier test")
	}
}

// via dials gw ("gw1" or "gw2") through its nginx port as login.
func via(t *testing.T, gw, login string) *gossh.Client {
	t.Helper()
	return st.Dial(t, st.Addr(t, "nginx", gatewayPorts[gw]), login)
}

// requireExec requires command on resource to exit 0 through gw1 and gw2
// within settle: the positive control before a refusal on the same resource.
func requireExec(t *testing.T, resource, command string) {
	t.Helper()
	for gw := range gatewayPorts {
		c, last := via(t, gw, "alice+"+resource), ""
		ran := func() bool {
			out, code := cluster.Exec(t, c, command)
			last = out
			return code == 0
		}
		if !within(settle, ran) {
			t.Fatalf("%s on %s via %s did not exit 0 within %s: %q", command, resource, gw, settle, last)
		}
	}
}

// syncSnapshot waits until gw1 and gw2 hold every policy change made so far:
// a snapshot is whole, so once a binding made now opens target2 on both, the
// earlier changes are there too.
func syncSnapshot(t *testing.T) {
	t.Helper()
	res, err := st.Edge.Access.CreateBinding(context.Background(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: st.AliceID.String(), ResourceId: st.Resources["target2"].String(),
	}))
	require.NoError(t, err)
	defer func() {
		_, err := st.Edge.Access.DeleteBinding(context.Background(), connect.NewRequest(&werbotv1.DeleteBindingRequest{Id: res.Msg.GetBinding().GetId()}))
		require.NoError(t, err)
	}()
	requireExec(t, "target2", "hostname")
}

// addResource creates resource name of typ on pool-a from cfg with a primary
// credential of kind and value, binds alice to it and deletes it in Cleanup.
func addResource(t *testing.T, name, typ string, cfg proto.Message, kind string, value []byte) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	a, err := anypb.New(cfg)
	require.NoError(t, err)
	res, err := st.Edge.Resources.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: name, Type: typ, GatewayId: st.PoolID.String(), Config: a,
	}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	t.Cleanup(func() {
		_, err := st.Edge.Resources.DeleteResource(context.Background(), connect.NewRequest(&werbotv1.DeleteResourceRequest{Id: id}))
		assert.NoError(t, err, "delete resource %s", name)
	})
	setCredential(t, uuid.MustParse(id), kind, value)
	_, err = st.Edge.Access.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: st.AliceID.String(), ResourceId: id,
	}))
	require.NoError(t, err)
	return uuid.MustParse(id)
}

// setCredential replaces the primary credential of resource.
func setCredential(t *testing.T, resource uuid.UUID, kind string, value []byte) {
	t.Helper()
	_, err := st.Edge.Resources.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: resource.String(), Kind: kind, Value: value,
	}))
	require.NoError(t, err)
}

// sessionCount counts the sessions of resource.
func sessionCount(t *testing.T, resource uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB.QueryRow(context.Background(), "SELECT count(*) FROM session WHERE resource_id = $1", resource).Scan(&n))
	return n
}

// within calls cond in the test goroutine every pollEvery until it holds or d passes.
func within(d time.Duration, cond func() bool) bool {
	for end := time.Now().Add(d); ; time.Sleep(pollEvery) {
		if cond() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// shell is an interactive session on an xterm PTY whose output the test reads.
type shell struct {
	in   io.Writer
	mu   sync.Mutex
	out  bytes.Buffer
	done chan struct{} // closed when the session ends
}

// openShell starts a login shell on c; the session closes with the test.
func openShell(t *testing.T, c *gossh.Client) *shell {
	t.Helper()
	sess, err := c.NewSession()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	require.NoError(t, sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{gossh.ECHO: 1}))
	sh := &shell{done: make(chan struct{})}
	sh.in, err = sess.StdinPipe()
	require.NoError(t, err)
	sess.Stdout, sess.Stderr = sh, sh
	require.NoError(t, sess.Shell())
	go func() {
		_ = sess.Wait()
		close(sh.done)
	}()
	return sh
}

func (sh *shell) Write(p []byte) (int, error) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.out.Write(p)
}

func (sh *shell) String() string {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.out.String()
}

// mark prints "mark:<word>" through the shell and waits 5 s for the command output.
func (sh *shell) mark(t *testing.T, word string) {
	t.Helper()
	_, err := io.WriteString(sh.in, "printf 'mark:%s\\n' "+word+"\r")
	require.NoError(t, err)
	if !within(5*time.Second, func() bool { return strings.Contains(sh.String(), "mark:"+word+"\r") }) {
		t.Fatalf("mark %q not printed; output:\n%s", word, sh.String())
	}
}

// startExec starts command as alice on target through gw; stderr comes line
// by line (CR kept) on lines, done closes when the session ends.
func startExec(t *testing.T, gw, command string) (lines <-chan string, done <-chan struct{}) {
	t.Helper()
	sess, err := via(t, gw, "alice+"+target).NewSession()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	stderr, err := sess.StderrPipe()
	require.NoError(t, err)
	sess.Stdout = io.Discard
	require.NoError(t, sess.Start(command))
	out, end := make(chan string, 16), make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			out <- sc.Text()
		}
		close(out)
		_ = sess.Wait() // the command's exit status: systemctl is absent on the target
		close(end)
	}()
	return out, end
}

// awaitEnd drains the rest of the stderr lines of startExec and waits for
// its session to end, both within d.
func awaitEnd(t *testing.T, lines <-chan string, done <-chan struct{}, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for lines != nil {
		select {
		case _, ok := <-lines:
			if !ok {
				lines = nil
			}
		case <-deadline:
			t.Fatalf("the command did not finish within %s", d)
		}
	}
	select {
	case <-done:
	case <-deadline:
		t.Fatalf("the command did not finish within %s", d)
	}
}

// nextLine returns the next stderr line of startExec within approvalWait.
func nextLine(t *testing.T, lines <-chan string) string {
	t.Helper()
	select {
	case l, ok := <-lines:
		require.True(t, ok, "stderr closed")
		return strings.TrimSuffix(l, "\r")
	case <-time.After(approvalWait):
		t.Fatalf("no stderr line within %s", approvalWait)
		return ""
	}
}
