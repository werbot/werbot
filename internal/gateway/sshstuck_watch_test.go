package gateway

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// Only an end that took the access away counts against the connection.
func TestAccessTaken(t *testing.T) {
	for cause, want := range map[error]bool{
		causeRevoked:                      true,
		causeStale:                        true,
		causeSupport:                      true,
		endCause("terminated"):            true,
		causeIdle:                         false,
		causeMax:                          false,
		causeShutdown:                     false,
		causeInternal:                     false,
		causeLost:                         false, // also errForwardNotReady and a gate that failed
		ErrLogout:                         false,
		endCause(endGateDenied):           false,
		endCause(EndReasonFilterFailed):   false,
		endCause("recording_unavailable"): false,
		errServed:                         false,
		context.Canceled:                  false,
		endCause("a new one"):             false,
		nil:                               false,
	} {
		assert.Equal(t, want, accessTaken(cause), "%v", cause)
	}
}

// blockedChannel is a channel whose calls wait until free closes.
type blockedChannel struct {
	gossh.Channel
	free   chan struct{}
	closes atomic.Int32
}

func (c *blockedChannel) Read([]byte) (int, error)  { <-c.free; return 0, nil }
func (c *blockedChannel) Write([]byte) (int, error) { <-c.free; return 0, nil }
func (c *blockedChannel) CloseWrite() error         { <-c.free; return nil }
func (c *blockedChannel) Close() error              { c.closes.Add(1); <-c.free; return nil }
func (c *blockedChannel) Stderr() io.ReadWriter     { return c }

type closeCount struct{ atomic.Int32 }

func (c *closeCount) Close() error { c.Add(1); return nil }

// The watch counts from the end of the session's own context and only while a
// call waits for the client.
func TestWatchClient(t *testing.T) {
	const grace = time.Minute
	setup := func(t *testing.T) (cl *sshClient, ch *blockedChannel, conn *closeCount, ctx context.Context, end context.CancelCauseFunc) {
		ch, conn = &blockedChannel{free: make(chan struct{})}, &closeCount{}
		cl = &sshClient{grace: grace, conn: conn, log: slog.New(slog.DiscardHandler), ended: make(chan struct{})}
		cl.ch = cl.channel(ch)
		ctx, end = context.WithCancelCause(context.WithValue(t.Context(), sshClientKey{}, cl))
		watchClient(ctx)
		return cl, ch, conn, ctx, end
	}
	for name, call := range map[string]func(ch *sshChannel){
		"a write":        func(ch *sshChannel) { _, _ = ch.Write(nil) },
		"a stderr write": func(ch *sshChannel) { _, _ = ch.Stderr().Write(nil) },
		"a half-close":   func(ch *sshChannel) { _ = ch.CloseWrite() },
	} {
		t.Run(name+" waits", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cl, ch, conn, _, end := setup(t)
				go call(cl.ch)
				time.Sleep(10 * grace)
				assert.Zero(t, ch.closes.Load(), "a session that runs may wait")
				end(causeRevoked)
				time.Sleep(grace/2 + 1)
				assert.Equal(t, int32(1), ch.closes.Load(), "the channel first")
				assert.Zero(t, conn.Load())
				time.Sleep(grace / 2)
				assert.Equal(t, int32(1), conn.Load())
				close(ch.free)
			})
		})
		t.Run(name+" waits past a limit", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cl, ch, conn, _, end := setup(t)
				go call(cl.ch)
				end(causeIdle)
				time.Sleep(grace/2 + 1)
				assert.Equal(t, int32(1), ch.closes.Load())
				time.Sleep(10 * grace)
				assert.Equal(t, int32(1), ch.closes.Load(), "once")
				assert.Zero(t, conn.Load())
				close(ch.free)
			})
		})
	}
	t.Run("a close waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cl, ch, conn, _, end := setup(t)
			cl.ch = nil // the watch adds no close of its own
			c := cl.channel(ch)
			go func() { _ = c.Close() }()
			end(causeRevoked)
			time.Sleep(grace + 1)
			assert.Equal(t, int32(1), conn.Load())
			close(ch.free)
		})
	})
	t.Run("none waits for long", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cl, ch, conn, _, end := setup(t)
			c := cl.ch
			cl.ch = nil                        // the close of the watch would wait here
			go func() { _, _ = c.Read(nil) }() // as the input of a shell does until its channel closes
			end(causeRevoked)
			time.Sleep(10*grace + 1)
			assert.Zero(t, conn.Load(), "the session takes its own time")
			for range 2 { // each one a new wait
				cl.calls.Add(1)
				time.Sleep(grace / 2)
				cl.calls.Add(-1) // the client took it
				time.Sleep(10 * grace)
			}
			assert.Zero(t, conn.Load())
			close(ch.free)
			close(cl.ended)
		})
	})
	ofChild := func(t *testing.T, parent context.Context, cause error) *sshClient {
		child := &sshClient{ended: make(chan struct{})}
		ctx, end := context.WithCancelCause(child.ofParent(t.Context(), parent))
		watchClient(ctx)
		end(cause)
		return child
	}
	for cause, closed := range map[error]int32{causeRevoked: 1, causeStale: 1, endCause("terminated"): 1,
		causeIdle: 0, causeMax: 0, endCause("recording_unavailable"): 0, errServed: 0} {
		t.Run("a child ends: "+cause.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cl, ch, conn, parent, end := setup(t)
				defer end(nil)
				child := ofChild(t, parent, cause)
				time.Sleep(10 * grace)
				assert.Zero(t, conn.Load(), "nothing waits for the client")
				go func() { _, _ = cl.ch.Write(nil) }()
				time.Sleep(2 * grace)
				assert.Equal(t, closed, conn.Load())
				assert.Zero(t, ch.closes.Load(), "the channel is the parent's")
				close(ch.free)
				close(child.ended)
				close(cl.ended)
			})
		})
	}
	t.Run("a child is over", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cl, ch, conn, parent, _ := setup(t)
			close(ofChild(t, parent, causeRevoked).ended)
			go func() { _, _ = cl.ch.Write(nil) }() // of the next command
			time.Sleep(10 * grace)
			assert.Zero(t, conn.Load())
			close(ch.free)
			close(cl.ended)
		})
	})
}

// The watch of a session is over with its Run.
func TestWatchEndsWithRun(t *testing.T) {
	e := floodSSH(t, Config{}, "flood")
	r := (&pipeEnv{}).req("flood", KindExec)
	r.Identity.Value = fp(e.keys["alice"])
	s, err := e.p.Open(t.Context(), r)
	require.NoError(t, err)
	s.Exec = &Exec{Command: "done", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, SetExitStatus: func(int) {}}
	c, ok := LookupConnector("flood")
	require.True(t, ok)
	ch := &blockedChannel{free: make(chan struct{})}
	defer close(ch.free)
	cl := &sshClient{}
	cl.ch = cl.channel(ch)
	require.NoError(t, (&sshHandler{p: e.p, log: slog.New(slog.DiscardHandler), stuckGrace: stuckGraceTest}).run(t.Context(), cl, s, c))
	cl.calls.Add(1) // a watch that goes on would close the channel
	require.Never(t, func() bool { return ch.closes.Load() > 0 }, 3*stuckGraceTest, stuckGraceTest/4)
}
