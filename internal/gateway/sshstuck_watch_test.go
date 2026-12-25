package gateway

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// blockedChannel is a channel whose calls wait until free closes and use their
// buffer then.
type blockedChannel struct {
	gossh.Channel
	free   chan struct{}
	closes atomic.Int32
	wrote  chan string // nil: nobody asks
}

func (c *blockedChannel) Read(p []byte) (int, error) { <-c.free; return copy(p, "late"), nil }
func (c *blockedChannel) Write(p []byte) (int, error) {
	<-c.free
	if c.wrote != nil {
		c.wrote <- string(p)
	}
	return len(p), nil
}
func (c *blockedChannel) CloseWrite() error     { <-c.free; return nil }
func (c *blockedChannel) Close() error          { c.closes.Add(1); <-c.free; return nil }
func (c *blockedChannel) Stderr() io.ReadWriter { return c }
func (c *blockedChannel) SendRequest(_ string, _ bool, p []byte) (bool, error) {
	_, err := c.Write(p)
	return true, err
}

type closeCount struct{ atomic.Int32 }

func (c *closeCount) Close() error { c.Add(1); return nil }

// watched is a session on a blockedChannel, watched until the end of ctx; other
// says whether its connection has another session.
type watched struct {
	cl   *sshClient
	ch   *blockedChannel
	conn *closeCount
	ctx  context.Context
	end  context.CancelCauseFunc
}

const watchGrace = time.Minute

func newWatched(t *testing.T, other bool) watched {
	w := watched{cl: newSSHClient(), ch: &blockedChannel{free: make(chan struct{})}, conn: &closeCount{}}
	idle := newConnIdle(0, newLeftCalls(w.conn, slog.DiscardHandler))
	if other {
		idle.running = 1
	}
	w.cl.grace, w.cl.conn, w.cl.ended = watchGrace, idle, make(chan struct{})
	w.cl.ch = w.cl.channel(w.ch)
	w.ctx, w.end = context.WithCancelCause(context.WithValue(t.Context(), sshClientKey{}, w.cl))
	watchClient(w.ctx)
	return w
}

// channelCalls are the calls that wait for the client.
var channelCalls = map[string]func(ch *sshChannel) error{
	"a write":        func(ch *sshChannel) error { _, err := ch.Write([]byte("text")); return err },
	"a stderr write": func(ch *sshChannel) error { _, err := ch.Stderr().Write([]byte("text")); return err },
	"a half-close":   func(ch *sshChannel) error { return ch.CloseWrite() },
	"a request":      func(ch *sshChannel) error { _, err := ch.SendRequest("exit-status", false, []byte("text")); return err },
}

// A call that waits for the client ends a grace after the session, whatever ended
// it, and is counted until the client answers.
func TestWatchLeavesCalls(t *testing.T) {
	for name, call := range channelCalls {
		for _, cause := range []error{causeRevoked, causeIdle, errServed, context.Canceled} {
			t.Run(name+", "+cause.Error(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newWatched(t, true)
					over := make(chan error, 1)
					go func() { over <- call(w.cl.ch) }()
					time.Sleep(10 * watchGrace)
					assert.Zero(t, w.ch.closes.Load(), "a session that runs may wait")
					w.end(cause)
					time.Sleep(watchGrace - time.Second)
					assert.Equal(t, int32(1), w.ch.closes.Load(), "the channel first")
					assert.Empty(t, over, "before the grace")
					time.Sleep(time.Second)
					synctest.Wait()
					require.Len(t, over, 1)
					require.ErrorIs(t, <-over, io.ErrClosedPipe)
					require.ErrorIs(t, call(w.cl.ch), io.ErrClosedPipe, "a later call waits for nothing")
					assert.Equal(t, 2, w.cl.conn.left, "the call and the close of the watch")
					assert.Zero(t, w.conn.Load(), "another session runs")
					close(w.ch.free)
					synctest.Wait()
					assert.Zero(t, w.cl.conn.left)
					assert.Empty(t, w.cl.conn.people.n)
				})
			})
		}
	}
}

// A call left behind has its own buffer: the caller uses its one on.
func TestLeftCallKeepsNoBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWatched(t, true)
		w.ch.wrote = make(chan string, 1)
		out, in := []byte("text"), make([]byte, 4)
		var both sync.WaitGroup
		both.Go(func() { _, _ = w.cl.ch.Write(out) })
		both.Go(func() { _, _ = w.cl.ch.Read(in) })
		w.end(causeIdle)
		both.Wait()
		copy(out, "used")
		copy(in, "used")
		close(w.ch.free)
		assert.Equal(t, "text", <-w.ch.wrote)
		synctest.Wait()
		assert.Equal(t, "used", string(in))
	})
}

// A session that takes its own time loses nothing: its input only reads, and a
// client that takes each call is not given up.
func TestWatchNoCallWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWatched(t, false)
		ch := w.cl.ch
		w.cl.ch = nil                       // the close of the watch would wait here
		go func() { _, _ = ch.Read(nil) }() // as the input of a shell does until its channel closes
		w.end(causeRevoked)
		time.Sleep(10*watchGrace - time.Second)
		for range 2 { // each one a new wait, seen by one look
			w.cl.calls.Add(1)
			time.Sleep(watchGrace / 10)
			w.cl.calls.Add(-1) // the client took it
			time.Sleep(10*watchGrace - watchGrace/10)
		}
		assert.False(t, closed(w.cl.left))
		assert.Zero(t, w.conn.Load())
		close(w.ch.free)
		close(w.cl.ended)
	})
}

// A call that begins to wait between the close of the channel and the grace ends with
// the grace. One after it, of a session that was slow itself, has a fifth of it.
func TestWatchGraceIsHard(t *testing.T) {
	for _, tc := range []struct{ begins, over time.Duration }{
		{0, watchGrace},
		{watchGrace - time.Second, watchGrace},
		{watchGrace + time.Second, watchGrace + 2*watchGrace/5},
	} {
		synctest.Test(t, func(t *testing.T) {
			w := newWatched(t, true)
			ch := w.cl.ch
			start := time.Now()
			w.end(causeIdle)
			time.Sleep(tc.begins)
			_, err := ch.Write([]byte("text"))
			require.ErrorIs(t, err, io.ErrClosedPipe)
			assert.Equal(t, tc.over, time.Since(start), "began to wait after %v", tc.begins)
			synctest.Wait()
			assert.Positive(t, w.ch.closes.Load(), "the client is told")
			close(w.ch.free)
		})
	}
}

// The first Close after the client was given up tells it, counted and with nobody
// waiting.
func TestCloseAfterGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWatched(t, true)
		w.cl.giveUp(false)
		require.ErrorIs(t, w.cl.ch.Close(), io.ErrClosedPipe)
		require.ErrorIs(t, w.cl.ch.Close(), io.ErrClosedPipe)
		synctest.Wait()
		assert.Equal(t, int32(1), w.ch.closes.Load())
		assert.Equal(t, 1, w.cl.conn.left)
		close(w.ch.free)
		synctest.Wait()
		assert.Zero(t, w.cl.conn.left)
		close(w.cl.ended)
	})
}

// A request left behind has its own payload.
func TestLeftRequestKeepsNoPayload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWatched(t, true)
		w.ch.wrote = make(chan string, 1)
		payload := []byte("text")
		go func() { time.Sleep(time.Second); w.cl.giveUp(false) }()
		_, err := w.cl.ch.SendRequest("exit-status", false, payload)
		require.ErrorIs(t, err, io.ErrClosedPipe)
		copy(payload, "used")
		close(w.ch.free)
		assert.Equal(t, "text", <-w.ch.wrote)
		close(w.cl.ended)
	})
}

// confirmConn confirms a channel at the moment the client is given up.
type confirmConn struct {
	gossh.Conn
	cl *sshClient
	ch gossh.Channel
}

func (c confirmConn) OpenChannel(string, []byte) (gossh.Channel, <-chan *gossh.Request, error) {
	reqs := make(chan *gossh.Request)
	close(reqs)
	c.cl.giveUp(false)
	return quietChannel{c.ch}, reqs, nil
}

// A connection of a forward confirmed at the moment its client is given up closes,
// whichever of the two came first, and is counted until then.
func TestForwardConfirmedAtGivingUp(t *testing.T) {
	for range 200 { // the order is by chance
		synctest.Test(t, func(t *testing.T) {
			w := newWatched(t, true)
			ctx := connContext{cw: &connWindow{}, idle: w.cl.conn}
			st, err := openForwarded(ctx, confirmConn{cl: w.cl, ch: w.ch}, w.cl, bindAddr{"localhost", 9000}, "127.0.0.1", 40000)
			require.ErrorIs(t, err, io.ErrClosedPipe)
			require.Nil(t, st)
			synctest.Wait()
			assert.Equal(t, int32(1), w.ch.closes.Load())
			assert.Equal(t, 1, w.cl.conn.left)
			close(w.ch.free)
			synctest.Wait()
			assert.Zero(t, w.cl.conn.left)
			assert.Empty(t, w.cl.conn.held)
			close(w.cl.ended)
		})
	}
}

// A child gives up the client of its parent, but only while it is not over itself.
func TestWatchChild(t *testing.T) {
	for _, over := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			w := newWatched(t, true)
			defer w.end(nil)
			child := &sshClient{ended: make(chan struct{})}
			ctx, end := context.WithCancelCause(child.ofParent(t.Context(), w.ctx))
			watchClient(ctx)
			end(causeIdle)
			if over {
				close(child.ended)
			}
			go func() { _, _ = w.cl.ch.Write([]byte("text")) }()
			time.Sleep(10 * watchGrace)
			assert.Equal(t, !over, closed(w.cl.left))
			assert.Zero(t, w.conn.Load(), "another session runs")
			close(w.ch.free)
			if !over {
				close(child.ended)
			}
			close(w.cl.ended)
		})
	}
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
	cl := newSSHClient()
	cl.ch = cl.channel(ch)
	require.NoError(t, (&sshHandler{p: e.p, log: slog.New(slog.DiscardHandler), stuckGrace: stuckGraceTest}).run(t.Context(), cl, s, c))
	cl.calls.Add(1) // a watch that goes on would close the channel
	require.Never(t, func() bool { return ch.closes.Load() > 0 }, 3*stuckGraceTest, stuckGraceTest/4)
}
