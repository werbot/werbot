package mcpserver

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	gliderssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// The calls of a run share one connection per resource, one after another
// and at once, the first dial included; each has its own session with its tool call.
func TestExecSharesConnection(t *testing.T) {
	const calls = 50
	for name, each := range map[string]func(func()){
		"one after another": func(f func()) {
			for range calls {
				f()
			}
		},
		"at once": func(f func()) {
			var wg sync.WaitGroup
			for range calls {
				wg.Go(f)
			}
			wg.Wait()
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newConnRig(t, echo)
			db := r.g.resource()
			db.Name = "db"
			r.a.resources = append(r.a.resources, db)
			each(func() {
				out, err := r.output(t.Context(), "srv", "id")
				assert.NoError(t, err)
				assert.Equal(t, "id", out)
			})
			assert.Len(t, r.d.list(), 1)
			_, envs, _ := r.g.seen()
			toolCalls := map[string]bool{}
			for _, e := range envs {
				toolCalls[e[0]] = true
			}
			assert.Len(t, toolCalls, calls, "a session with its tool call for every call")

			_, err := r.output(t.Context(), "db", "id")
			require.NoError(t, err)
			assert.Len(t, r.d.list(), 2, "another resource has its own connection")
			users, _, _ := r.g.seen()
			assert.Equal(t, "alice+db", users[calls])
		})
	}
}

// A kept connection that broke or stopped answering between two calls is
// replaced within the call: nothing has started on it.
func TestExecReplacesLostConnection(t *testing.T) {
	for name, lose := range map[string]func(*testConn){
		"broken": func(c *testConn) { _ = c.Conn.Close() },
		"silent": func(c *testConn) { c.mute.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newConnRig(t, echo)
			r.b.conns.openLimit = 200 * time.Millisecond
			r.runs(t, "one")
			lose(r.d.list()[0])
			r.runs(t, "two")
			assert.Len(t, r.d.list(), 2)
			_, _, commands := r.g.seen()
			assert.Equal(t, []string{"one", "two"}, commands, "each command ran once")
			r.d.firstCloses(t)
		})
	}
}

// waitCommands waits until the gateway has listed n commands: a session is
// started before its handler lists the command.
func (g *fakeGateway) waitCommands(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, _, commands := g.seen()
		return len(commands) == n
	}, 10*time.Second, time.Millisecond)
}

// A connection lost while a command runs, or while it starts, is an error of
// the call: the command never runs again.
func TestExecLostCommandNotRepeated(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		r := newConnRig(t, echo)
		r.runs(t, "one")
		res, err := r.exec(t.Context(), "srv", "hang")
		require.NoError(t, err)
		r.g.waitCommands(t, 2)
		_ = r.d.list()[0].Conn.Close()
		_, err = res.Wait()
		require.Error(t, err)
		_, _, commands := r.g.seen()
		assert.Equal(t, []string{"one", "hang"}, commands)
		assert.Len(t, r.d.list(), 1)
	})
	t.Run("starting", func(t *testing.T) {
		r := newConnRig(t, echo)
		var started atomic.Int32
		g := startGateway(t, r.a.ca.PublicKey(), func(_ *fakeGateway, srv *gliderssh.Server) {
			srv.Handler = func(s gliderssh.Session) { _ = s.Exit(0) }
			srv.SessionRequestCallback = func(s gliderssh.Session, _ string) bool {
				if s.RawCommand() == "lost" { // the request came, its answer never does
					started.Add(1)
					_ = r.d.list()[0].Conn.Close()
				}
				return true
			}
		})
		r.a.set(func() { r.a.resources = []*werbotv1.AccessibleResource{g.resource()} })
		_, err := r.output(t.Context(), "srv", "one")
		require.NoError(t, err)
		_, err = r.exec(t.Context(), "srv", "lost")
		require.Error(t, err)
		assert.EqualValues(t, 1, started.Load())
		assert.Len(t, r.d.list(), 1)
		_, err = r.output(t.Context(), "srv", "next")
		require.NoError(t, err, "the next call dials again")
	})
}

// A call that ends takes only its own session with it: a canceled wait for
// the shared dial, a closed command.
func TestExecEndsOnlyItself(t *testing.T) {
	r := newConnRig(t, echo)
	r.d.gate = make(chan struct{})
	first, cancel := context.WithCancel(t.Context())
	errs := make(chan error, 2)
	go func() { _, err := r.output(first, "srv", "first"); errs <- err }()
	require.Eventually(t, func() bool { return len(r.d.list()) == 1 }, 2*time.Second, time.Millisecond)
	go func() { _, err := r.output(t.Context(), "srv", "second"); errs <- err }()
	require.Eventually(t, func() bool {
		r.b.conns.mu.Lock()
		defer r.b.conns.mu.Unlock()
		return r.b.conns.current["srv"].uses == 2
	}, 2*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-errs, context.Canceled, "a call that left does not wait for the dial")
	close(r.d.gate)
	require.NoError(t, <-errs, "the dial goes on for the other call")

	res, err := r.exec(t.Context(), "srv", "hang")
	require.NoError(t, err)
	other, err := r.exec(t.Context(), "srv", "hang")
	require.NoError(t, err)
	require.NoError(t, res.Close())
	<-r.g.closed // the command of the closed call ended
	r.runs(t, "beside")
	select {
	case <-r.g.closed:
		t.Fatal("the other command ended too")
	default:
	}
	require.NoError(t, other.Close())
	<-r.g.closed
	assert.Len(t, r.d.list(), 1)
}

// A dial nobody waits for ends.
func TestExecCanceledDialEnds(t *testing.T) {
	r := newConnRig(t, echo)
	r.d.gate = make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := r.output(ctx, "srv", "id")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	r.d.mu.Lock()
	r.d.gate = nil
	r.d.mu.Unlock()
	r.runs(t, "id")
	assert.Len(t, r.d.list(), 2)
}

// A new command needs the certificate a new connection would: with a renewed
// one it takes another connection, without one it does not start. A command
// that runs keeps the connection it has.
func TestExecRenewedCertificate(t *testing.T) {
	r := newConnRig(t, echo)
	r.a.set(func() { r.a.certLeft = 5 * time.Minute }) // renewed on the next call
	running, err := r.exec(t.Context(), "srv", "hang")
	require.NoError(t, err)
	r.g.waitCommands(t, 1) // so that it is listed before the commands after it
	r.a.set(func() { r.a.certErr = connect.NewError(connect.CodePermissionDenied, nil) })
	_, err = r.exec(t.Context(), "srv", "refused")
	require.Error(t, err)

	r.a.set(func() { r.a.certLeft, r.a.certErr = 0, nil })
	r.runs(t, "two")
	r.runs(t, "three")
	require.Len(t, r.d.list(), 2)
	_, _, commands := r.g.seen()
	assert.Equal(t, []string{"hang", "two", "three"}, commands)
	assert.False(t, r.d.list()[0].closed.Load(), "a command still runs on the first connection")
	require.NoError(t, running.Close())
	r.d.firstCloses(t)
}

// A pool with another address, URL or host key takes another connection, also
// when the old one still works.
func TestExecNewEndpoint(t *testing.T) {
	for name, change := range map[string]func(r *werbotv1.AccessibleResource, other *fakeGateway){
		"address": func(r *werbotv1.AccessibleResource, _ *fakeGateway) {
			r.SshAddress = strings.Replace(r.SshAddress, "127.0.0.1", "localhost", 1)
		},
		"websocket": func(r *werbotv1.AccessibleResource, _ *fakeGateway) { r.WsUrl = "wss://gw.example.test/v1/ssh" },
		"relay": func(r *werbotv1.AccessibleResource, _ *fakeGateway) {
			r.RelayUrl = "wss://werbot.example.test/v1/ssh/" + uuid.NewString()
		},
		"host key": func(r *werbotv1.AccessibleResource, _ *fakeGateway) { r.HostKey += " listed anew" },
		"gateway": func(r *werbotv1.AccessibleResource, other *fakeGateway) {
			r.SshAddress, r.HostKey = other.addr, other.hostKey
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newConnRig(t, echo)
			r.b.cache.ttl = 0
			r.runs(t, "one")
			r.runs(t, "two")
			require.Len(t, r.d.list(), 1)
			other, changed := newFakeGateway(t, r.a.ca.PublicKey(), echo), r.g.resource()
			change(changed, other)
			r.a.set(func() { r.a.resources = []*werbotv1.AccessibleResource{changed} })
			r.runs(t, "three")
			assert.Len(t, r.d.list(), 2)
			r.d.firstCloses(t)
		})
	}
}

// A connection closes after idle without a call, never under a running one.
func TestExecIdleConnectionCloses(t *testing.T) {
	r := newConnRig(t, echo)
	r.b.conns.idle = 50 * time.Millisecond
	res, err := r.exec(t.Context(), "srv", "hang")
	require.NoError(t, err)
	r.runs(t, "beside")
	time.Sleep(4 * r.b.conns.idle)
	r.b.conns.expire(r.b.conns.current["srv"]) // a timer that fired as the call came
	time.Sleep(r.b.conns.idle)
	assert.False(t, r.d.list()[0].closed.Load())
	require.NoError(t, res.Close())
	r.d.firstCloses(t)
	r.runs(t, "again")
	assert.Len(t, r.d.list(), 2)
}

// The end of the run closes its connections before the server ends the run;
// no command starts after it.
func TestRunEndClosesConnections(t *testing.T) {
	a, d := newFakeAPI(t), &dials{}
	g := newFakeGateway(t, a.ca.PublicKey(), echo)
	a.resources = []*werbotv1.AccessibleResource{g.resource()}
	h := startRun(t, Options{Profile: a.profile(), Dial: d.dial})
	callTool(t, h.sdk(t), "ssh_exec", map[string]any{"resource": "srv", "command": "id"})
	require.Len(t, d.list(), 1)
	require.False(t, d.list()[0].closed.Load(), "kept for the next call")
	require.NoError(t, h.stop(t))
	assert.True(t, d.list()[0].closed.Load())
	assert.Len(t, a.endedRuns(), 1)

	r := newConnRig(t, echo)
	res, err := r.exec(t.Context(), "srv", "hang")
	require.NoError(t, err)
	r.b.conns.close()
	assert.True(t, r.d.list()[0].closed.Load(), "close waits for the connections")
	_, err = res.Wait()
	require.Error(t, err, "a running command ends with the run")
	_, err = r.exec(t.Context(), "srv", "id")
	require.ErrorIs(t, err, errConnsClosed)
}
