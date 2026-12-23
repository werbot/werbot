package kubeproxy_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// tide holds floods back until all are ready.
type tide struct {
	start       chan struct{}
	ready, sent atomic.Int64 // floods that wait for start, and their bytes
}

func newTide() *tide { return &tide{start: make(chan struct{})} }

func (f *tide) wait() { f.ready.Add(1); <-f.start }

// flow lets n floods go; the heap they are measured against is that before.
func (f *tide) flow(t *testing.T, n int64) (before int64) {
	t.Helper()
	require.Eventually(t, func() bool { return f.ready.Load() == n }, 10*time.Second, time.Millisecond)
	before = liveHeap()
	close(f.start)
	return before
}

// pour writes to c without end.
func (f *tide) pour(c *rawClient) {
	f.wait()
	for b := make([]byte, 32<<10); c.write(b) == nil; {
		f.sent.Add(int64(len(b)))
	}
}

// flooded is a pod whose command x floods its output with f. Any other command is one of
// shell.
func flooded(f *tide) http.HandlerFunc {
	const stdout, longest = 3, kubeproxy.MaxClusterData
	flood := rawCluster(switched, func(_ *http.Request, c net.Conn) {
		answers(nil, c, 3)
		go io.Copy(io.Discard, c) //nolint:errcheck // the pings of the gateway
		b := append(frame(stdout, longest), make([]byte, longest)...)
		f.wait()
		for {
			n, err := c.Write(b)
			if f.sent.Add(int64(n)); err != nil {
				return
			}
		}
	})
	sh := kubetest.Exec(shell)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("command") == "x" {
			flood(w, r)
			return
		}
		sh(w, r)
	}
}

// unread opens n commands x of e whose client reads nothing until the test ends.
func (e *execEnv) unread(t *testing.T, connect func(*testing.T, *half) *rawClient, n int) {
	t.Helper()
	for range n {
		c := connect(t, e.half())
		c.conn.mu.Lock()
		t.Cleanup(c.conn.mu.Unlock)
	}
}

// liveHeap is the heap without garbage.
func liveHeap() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC() // what a finalizer or a pool kept
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec // a heap
}

// mostHeld is the bound for one side of the commands of a session: what may wait, and the
// pieces on their way through the buffers of each copy and of TLS.
const mostHeld = kubeproxy.MaxStreams * (kubeproxy.MaxHeld + 256<<10)

// requireHeld checks what the gateway keeps of n floods f.
func requireHeld(t *testing.T, f *tide, n, least, most int64) {
	t.Helper()
	before := f.flow(t, n)
	still(t, f.sent.Load)
	held := liveHeap() - before
	t.Logf("%d KiB sent, %d KiB held, bound %d KiB", f.sent.Load()>>10, held>>10, most>>10)
	require.GreaterOrEqual(t, f.sent.Load(), least, "positive control: the flood came up to the limit")
	require.Less(t, held, most)
}

// A cluster that floods every command of a session makes the gateway hold what one side
// of a command may, for each, and no more. Its commands go on: the limit cuts nobody.
func TestHeldOfClusterBounded(t *testing.T) {
	for protocol, connect := range rawClients {
		t.Run(protocol, func(t *testing.T) {
			used := kubeproxy.SetHeld(t, 1<<40)
			f := newTide()
			e := newExecEnvOf(t, (*execEnv).overHTTP, flooded(f))
			e.kids.forget = true
			e.unread(t, connect, kubeproxy.MaxStreams)
			requireHeld(t, f, kubeproxy.MaxStreams, kubeproxy.MaxStreams*kubeproxy.MaxHeld, mostHeld)
			require.Positive(t, used())
			require.Empty(t, e.over, "none has ended")
			e.end(reason("terminated"))
			for range kubeproxy.MaxStreams {
				e.half().requireEnded(t, 10*time.Second)
			}
			require.Zero(t, used())
		})
	}
}

// What a client read is not kept while its command goes on: the package keeps the frames
// it had queued.
func TestHeldIsFreeOnceRead(t *testing.T) {
	const commands, size = 8, 24 << 20 // more than the gateway and the kernel take
	f := newTide()
	e := newExecEnv(t, (*execEnv).overHTTP, func(ctx context.Context, c *kubetest.Command) error {
		f.wait()
		err := write(&kubetest.Command{Streams: kubeproxy.Streams{Stdout: io.MultiWriter(c.Stdout, countTo(&f.sent))}}, size)
		<-ctx.Done()
		return err
	})
	e.kids.forget = true
	var clients []*rawClient
	for range commands {
		clients = append(clients, rawWebSocket(t, e.half()))
		clients[len(clients)-1].conn.mu.Lock()
	}
	before := f.flow(t, commands)
	require.Less(t, still(t, f.sent.Load), int64(commands*size), "positive control: the output waits")
	for _, c := range clients {
		c.conn.mu.Unlock()
		_, err := io.CopyN(io.Discard, c.out, size)
		require.NoError(t, err)
	}
	held := liveHeap() - before
	t.Logf("%d KiB held", held>>10)
	require.Less(t, held, int64(commands*256<<10))
}

// So does a client whose commands read nothing.
func TestHeldOfClientBounded(t *testing.T) {
	used := kubeproxy.SetHeld(t, 1<<40)
	f := newTide()
	e := newExecEnv(t, (*execEnv).overHTTP, func(ctx context.Context, _ *kubetest.Command) error { <-ctx.Done(); return ctx.Err() })
	e.kids.opening = func(ctx context.Context, _ gateway.ChildRequest) error { <-ctx.Done(); return context.Cause(ctx) } // so that no other queue is in the way
	for range kubeproxy.MaxStreams {
		c := rawSPDY(t, e.half())
		go f.pour(c)
	}
	requireHeld(t, f, kubeproxy.MaxStreams, kubeproxy.MaxStreams*kubeproxy.MaxHeld, mostHeld)
	require.Empty(t, e.over, "none has ended")
	e.end(reason("terminated"))
	for range kubeproxy.MaxStreams {
		e.half().requireEnded(t, 10*time.Second)
	}
	require.Zero(t, used())
}

// A port-forward holds a piece for each direction, whatever comes: it queues nothing.
func TestHeldOfPortForwardBounded(t *testing.T) {
	eachTunnel(t, func(t *testing.T, serve func(*forwardEnv, *testing.T) string, protocol string) {
		f := newTide()
		e := newForward(t, func(_ string, conn io.ReadWriteCloser) error {
			f.wait()
			for b := make([]byte, 32<<10); ; f.sent.Add(int64(len(b))) {
				if _, err := conn.Write(b); err != nil {
					return nil
				}
			}
		})
		const tunnels = 8 // at werbot connect each is a session
		at := serve(e, t)
		for range tunnels {
			tn := openTunnel(t, at, protocol, 0)
			tn.port(t, "80")
			tn.conn.mu.Lock()
			t.Cleanup(tn.conn.mu.Unlock)
		}
		requireHeld(t, f, tunnels, tunnels*64<<10, tunnels*256<<10)
	})
}

// slowWriter keeps what it gets; the first write waits for gate.
type slowWriter struct {
	gate chan struct{}
	got  bytes.Buffer
}

func (w *slowWriter) Write(p []byte) (int, error) {
	<-w.gate
	return w.got.Write(p)
}
