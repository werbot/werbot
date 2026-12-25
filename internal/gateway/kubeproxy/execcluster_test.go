package kubeproxy_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/spdystream/spdy"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// The frames of a cluster that is not as it should be: these tests write them one
// by one.

// answers answers the first n streams an exec opens, in the order of its channels.
func answers(t testing.TB, c net.Conn, n int) *spdy.Framer {
	f, err := spdy.NewFramer(c, c)
	if err != nil {
		t.Error(err)
		return nil
	}
	for i := 0; i < n; {
		got, err := f.ReadFrame()
		if err != nil {
			return f // the client left
		}
		if syn, ok := got.(*spdy.SynStreamFrame); ok {
			if f.WriteFrame(&spdy.SynReplyFrame{StreamId: syn.StreamId, Headers: http.Header{}}) != nil {
				return f
			}
			i++
		}
	}
	return f
}

// closeCounter counts the connections of a dialer that were closed.
type closeCounter struct {
	net.Conn
	once   sync.Once
	closed *atomic.Int32
}

func (c *closeCounter) Close() error {
	c.once.Do(func() { c.closed.Add(1) })
	return c.Conn.Close()
}

// countCloses counts the connections to the API server that are closed.
func (e *env) countCloses() *atomic.Int32 {
	n, dial := &atomic.Int32{}, e.session.Dial
	e.session.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		return &closeCounter{Conn: c, closed: n}, err
	}
	return n
}

// drain reads c until the client left. The loopback of macOS loses a reset now and
// then, which the deadline makes up for: the test judges the end of the gateway.
func drain(c net.Conn) { drainFor(c, time.Second) }

func drainFor(c net.Conn, d time.Duration) {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, _ = io.Copy(io.Discard, c)
}

// Whoever leaves while the streams are being opened, nothing of the exec stays.
// Which goroutine of the package comes first is left to chance, so each case runs
// many times.
func TestExecEndsWhileOpening(t *testing.T) {
	const runs = 150
	reached := make(chan struct{}, 1)
	for name, leave := range map[string]func(c net.Conn, f *spdy.Framer){
		"cluster leaves":       func(net.Conn, *spdy.Framer) {},
		"cluster says goodbye": func(c net.Conn, f *spdy.Framer) { _ = f.WriteFrame(&spdy.GoAwayFrame{}); drain(c) },
		"cluster resets the next": func(c net.Conn, f *spdy.Framer) {
			_ = f.WriteFrame(&spdy.RstStreamFrame{StreamId: 5, Status: spdy.RefusedStream})
			drain(c)
		},
		"client leaves": func(c net.Conn, _ *spdy.Framer) { reached <- struct{}{}; drain(c) },
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			var n atomic.Int32
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, c net.Conn) {
				leave(c, answers(t, c, int(n.Add(1))%3)) // of 3
			})}})
			closed := e.countCloses()
			c, call, want := e.cluster(t), e.call(t, []string{"x"}, "stderr"), kubeproxy.ErrTruncated
			if name == "client leaves" {
				want = context.Canceled
			}
			for i := range runs {
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- c.Exec(ctx, call, kubeproxy.Streams{Stdout: io.Discard, Stderr: io.Discard}) }()
				if name == "client leaves" {
					<-reached
					cancel()
				}
				require.ErrorIs(t, wait(t, done, 3*time.Second), want)
				cancel()
				require.EqualValues(t, i+1, closed.Load(), "the connection is closed when Exec returns")
			}
		})
	}
}

// Only frames of a kubelet pass, each of a bounded size: one gateway serves many
// clusters.
func TestExecFramesBounded(t *testing.T) {
	const stdout, status, longest = 1, 3, kubeproxy.MaxClusterData
	late := bytes.Repeat(append(frame(stdout, longest), make([]byte, longest)...), 2*kubeproxy.MaxHeld/longest) // nobody reads it: it must not wait
	success := kubeproxy.StatusOf(nil)
	end := append(frame(status, uint32(len(success)), success...), frame(status, 1<<24)...) //nolint:gosec // short
	for name, c := range map[string]struct {
		frame []byte
		out   int // bytes of the output; the exec ends well
	}{
		"nothing":            {nil, 0},
		"ping":               {frame(spdyControl|6, 4, 0, 0, 0, 2), 0},
		"longest data":       {append(frame(stdout, longest), make([]byte, longest)...), longest},
		"longer data":        {frame(stdout, longest+1), -1},
		"end by reset":       {frame(spdyControl|3, 8, 0, 0, 0, stdout, 0, 0, 0, 5), 0},
		"reset of no stream": {frame(spdyControl|3, 8, 0, 0, 0, 9, 0, 0, 0, 5), -1},
		"data after an end":  {append(frame(stdout, 1<<24), late...), 0},
		"data after a reset": {append(frame(spdyControl|3, 8, 0, 0, 0, stdout, 0, 0, 0, 5), late...), 0},
		"longer control":     {frame(spdyControl|6, 513, 0, 0, 0, 2), -1},
		"second answer":      {frame(spdyControl|2, 10, 0, 0, 0, stdout), -1},
		"own stream":         {frame(spdyControl|1, 10, 0, 0, 0, 2), -1},
		"headers":            {frame(spdyControl|8, 10, 0, 0, 0, stdout), -1},
		"settings":           {frame(spdyControl|4, 4, 0, 0, 0, 0), -1},
		"goodbye":            {frame(spdyControl|7, 8, 0, 0, 0, 0, 0, 0, 0, 0), -1},
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, conn net.Conn) {
				answers(t, conn, 2)
				_, _ = conn.Write(c.frame)
				if c.out >= 0 { // else the frame alone ends the exec
					_, _ = conn.Write(append(frame(stdout, 1<<24), end...))
				}
				drainFor(conn, 4*time.Second) // longer than the exec has: not the cluster ends it
			})}})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var out bytes.Buffer
			err := e.cluster(t).Exec(ctx, e.call(t, []string{"x"}), kubeproxy.Streams{Stdout: &out})
			if c.out < 0 {
				require.ErrorIs(t, err, kubeproxy.ErrTruncated)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.out, out.Len())
		})
	}
}

// A command that is over before the exec looks at its streams ended well.
func TestExecShortCommand(t *testing.T) {
	noNewGoroutines(t)
	success := kubeproxy.StatusOf(nil)
	all := append(frame(1, 1<<24|2, 'h', 'i'), frame(3, 1<<24|uint32(len(success)), success...)...) //nolint:gosec // short
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, c net.Conn) {
		answers(t, c, 2)
		_, _ = c.Write(all)
	})}})
	c := e.cluster(t)
	for range 200 {
		out, err := e.run(t, c, "x")
		require.NoError(t, err)
		require.Equal(t, "hi", out)
	}
}

// A cluster that sends more than the package queues before all streams are open does
// not hold the end of the exec either.
func TestExecEndsWhileFlooded(t *testing.T) {
	noNewGoroutines(t)
	full := make(chan struct{})
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, c net.Conn) {
		answers(t, c, 1)
		for range 200 {
			_, _ = c.Write(frame(1, 1, 'x'))
		}
		close(full)
		drain(c)
	})}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- e.cluster(t).Exec(ctx, e.call(t, []string{"x"}), kubeproxy.Streams{Stdout: io.Discard})
	}()
	<-full
	time.Sleep(50 * time.Millisecond) // until the queue is full: nothing tells
	cancel()
	require.ErrorIs(t, wait(t, done, 3*time.Second), context.Canceled)
}

// The connection of a quiet command is kept awake.
func TestExecPings(t *testing.T) {
	noNewGoroutines(t)
	kubeproxy.SetStreamTimes(t, 0, 10*time.Millisecond, 0)
	pings := make(chan struct{}, 1)
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, c net.Conn) {
		f := answers(t, c, 2)
		for n := 0; ; {
			got, err := f.ReadFrame()
			if err != nil {
				return
			}
			if ping, ok := got.(*spdy.PingFrame); ok {
				_ = f.WriteFrame(ping)
				if n++; n == 3 {
					pings <- struct{}{}
				}
			}
		}
	})}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- e.cluster(t).Exec(ctx, e.call(t, []string{"x"}), kubeproxy.Streams{Stdout: io.Discard})
	}()
	select {
	case <-pings:
	case <-time.After(5 * time.Second):
		t.Error("no ping came")
	}
	cancel()
	require.ErrorIs(t, wait(t, done, 3*time.Second), context.Canceled)
}

// An input the cluster does not read does not hold the end of the exec.
func TestExecEndsWithInputUnread(t *testing.T) {
	noNewGoroutines(t)
	full := make(chan struct{})
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, c net.Conn) {
		answers(t, c, 3)
		<-full
	})}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- e.cluster(t).Exec(ctx, e.call(t, []string{"x"}, "stdin"), kubeproxy.Streams{Stdin: endless{}, Stdout: io.Discard})
	}()
	time.Sleep(200 * time.Millisecond) // a full connection: nothing to wait for but time
	cancel()
	require.ErrorIs(t, wait(t, done, 3*time.Second), context.Canceled)
	close(full)
}
