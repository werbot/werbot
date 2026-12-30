package mcpserver

import (
	"context"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	gliderssh "github.com/gliderlabs/ssh"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// notReadyRig is a run whose first command goes well; from the second on
// answer runs on the first connection, any other connection answers "ok".
func notReadyRig(t *testing.T, answer func(a *fakeAPI, s gliderssh.Session)) (*fakeGateway, *dials, *mcp.ClientSession) {
	t.Helper()
	a, d := newFakeAPI(t), &dials{}
	g := newFakeGateway(t, a.ca.PublicKey(), func(g *fakeGateway, s gliderssh.Session) {
		_, _, commands := g.seen()
		if len(commands) > 1 && s.RemoteAddr().String() == d.list()[0].LocalAddr().String() {
			answer(a, s)
			return
		}
		_, _ = io.WriteString(s, "ok")
		_ = s.Exit(0)
	})
	a.resources, a.run = []*werbotv1.AccessibleResource{g.resource()}, &werbotv1.AgentRun{}
	cs := startRun(t, Options{Profile: a.profile(), Dial: d.dial, pendingAfter: testPendingAfter}).sdk(t)
	require.Equal(t, "ok", srvExec(t, cs, "first").Stdout)
	return g, d, cs
}

func srvExec(t *testing.T, cs *mcp.ClientSession, command string) ExecOutput {
	t.Helper()
	return decode[ExecOutput](t, callTool(t, cs, "ssh_exec", map[string]any{"resource": "srv", "command": command}))
}

// A connection lost while the command starts is the error of ssh_exec: the
// tool does not run it again either.
func TestExecToolLostStart(t *testing.T) {
	a, d := newFakeAPI(t), &dials{}
	var mu sync.Mutex
	var commands []string
	g := startGateway(t, a.ca.PublicKey(), func(_ *fakeGateway, srv *gliderssh.Server) {
		srv.Handler = func(s gliderssh.Session) { _, _ = io.WriteString(s, "ok"); _ = s.Exit(0) }
		srv.SessionRequestCallback = func(s gliderssh.Session, _ string) bool {
			mu.Lock()
			defer mu.Unlock()
			commands = append(commands, s.RawCommand())
			if s.RawCommand() == "lost" {
				_ = d.list()[0].Conn.Close()
			}
			return true
		}
	})
	a.resources = []*werbotv1.AccessibleResource{g.resource()}
	cs := startRun(t, Options{Profile: a.profile(), Dial: d.dial}).sdk(t)
	require.Equal(t, "ok", srvExec(t, cs, "first").Stdout)
	errText(t, callTool(t, cs, "ssh_exec", map[string]any{"resource": "srv", "command": "lost"}))
	require.Equal(t, "ok", srvExec(t, cs, "next").Stdout)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"first", "lost", "next"}, commands)
}

// A call canceled while its command starts leaves no command behind: the
// session closes once the gateway answers, though another command keeps the
// connection.
func TestExecCanceledStartEnds(t *testing.T) {
	r := newConnRig(t, echo)
	asked, answer := make(chan struct{}), make(chan struct{})
	g := startGateway(t, r.a.ca.PublicKey(), func(g *fakeGateway, srv *gliderssh.Server) {
		srv.Handler = func(s gliderssh.Session) { g.silent(s) }
		srv.SessionRequestCallback = func(s gliderssh.Session, _ string) bool {
			if s.RawCommand() == "late" {
				close(asked)
				<-answer
			}
			return true
		}
	})
	r.a.set(func() { r.a.resources = []*werbotv1.AccessibleResource{g.resource()} })
	other, err := r.exec(t.Context(), "srv", "hang")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-asked; cancel() }()
	_, err = r.exec(ctx, "srv", "late")
	require.ErrorIs(t, err, context.Canceled)
	close(answer)
	select {
	case <-g.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the command of the canceled call runs on")
	}
	assert.False(t, r.d.list()[0].closed.Load(), "the other command keeps the connection")
	require.NoError(t, other.Close())
	r.d.firstCloses(t)
}

func refuse(s gliderssh.Session, text string) {
	_, _ = io.WriteString(s, text+"\r\n")
	_ = s.Exit(1)
}

// A gateway that takes no new sessions (it drains, it is busy) loses its kept
// connection, and the call runs once on another one. It has started nothing:
// the server has no session of the call.
func TestExecLeavesFullGateway(t *testing.T) {
	for _, text := range []string{notReadyText, heldText, busyText} {
		t.Run(text, func(t *testing.T) {
			g, d, cs := notReadyRig(t, func(_ *fakeAPI, s gliderssh.Session) { refuse(s, text) })
			assert.Equal(t, "ok", srvExec(t, cs, "uname").Stdout)
			assert.Equal(t, "ok", srvExec(t, cs, "next").Stdout)
			assert.Len(t, d.list(), 2)
			_, _, commands := g.seen()
			assert.Equal(t, []string{"first", "uname", "uname", "next"}, commands)
			d.firstCloses(t)
		})
	}
}

// The text alone never runs a command again: a session of the call on the
// server, a list that may miss it or an approval wait before it keep the
// refusal. The next call takes another connection all the same.
func TestExecNotReadyMayHaveStarted(t *testing.T) {
	want := ExecOutput{Status: "error", Message: notReadyText, Stdout: notReadyText + "\r\n"}
	for name, answer := range map[string]func(a *fakeAPI, s gliderssh.Session){
		"the command printed it": func(a *fakeAPI, s gliderssh.Session) {
			env := s.Environ()
			i := slices.IndexFunc(env, func(kv string) bool { return len(kv) > len(sshca.EnvToolCall) })
			a.set(func() {
				a.sessions = []*werbotv1.RunSession{{ToolCallId: env[i][len(sshca.EnvToolCall)+1:]}}
			})
		},
		"the list is cut": func(a *fakeAPI, _ gliderssh.Session) {
			a.set(func() { a.sessions = slices.Repeat([]*werbotv1.RunSession{{}}, maxRunSessions) })
		},
		"the server does not answer": func(a *fakeAPI, _ gliderssh.Session) {
			a.set(func() { a.runErr = connect.NewError(connect.CodeUnavailable, nil) })
		},
		"after an approval wait": func(_ *fakeAPI, s gliderssh.Session) { _, _ = io.WriteString(s.Stderr(), waitNotice) },
	} {
		t.Run(name, func(t *testing.T) {
			g, d, cs := notReadyRig(t, func(a *fakeAPI, s gliderssh.Session) { answer(a, s); refuse(s, notReadyText) })
			out := srvExec(t, cs, "uname")
			require.NotNil(t, out.ExitCode)
			assert.Equal(t, 1, *out.ExitCode)
			assert.Equal(t, []string{want.Status, want.Message, want.Stdout}, []string{out.Status, out.Message, out.Stdout})
			assert.Len(t, d.list(), 1)
			_, _, commands := g.seen()
			assert.Equal(t, []string{"first", "uname"}, commands)
		})
	}
}

// A connection dialed for the call is not dialed twice, as with a gateway
// that stays the only one.
func TestExecNotReadyOnNewConnection(t *testing.T) {
	a, d := newFakeAPI(t), &dials{}
	g := newFakeGateway(t, a.ca.PublicKey(), func(_ *fakeGateway, s gliderssh.Session) { refuse(s, notReadyText) })
	a.resources, a.run = []*werbotv1.AccessibleResource{g.resource()}, &werbotv1.AgentRun{}
	cs := startRun(t, Options{Profile: a.profile(), Dial: d.dial}).sdk(t)
	assert.Equal(t, notReadyText, srvExec(t, cs, "uname").Message)
	assert.Len(t, d.list(), 1)
	assert.Equal(t, notReadyText, srvExec(t, cs, "uname").Message)
	assert.Len(t, d.list(), 2, "the refusing connection is not kept")
}

// A held server is an error of the call with the text of the gateway: neither a refusal of
// the command nor its output.
func TestExecRefusalHeld(t *testing.T) {
	const want = "Werbot is waiting for its operator to confirm this installation, contact your administrator"
	status, message := gatewayStatus(want+"\r\n", 1, "srv")
	assert.Equal(t, []string{"error", want}, []string{status, message})
}
