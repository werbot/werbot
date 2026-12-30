package kubeproxy_test

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A cluster that sent everything closes its connection while the client still reads. What
// the gateway did not read yet waits in the kernels on both sides, and that of the
// cluster drops its part at the first byte that comes from the gateway. So no ping may
// come, and what the client sends must do no harm to what arrived.
func TestExecEndReadLater(t *testing.T) {
	const beat, piece = 10 * time.Millisecond, 32 << 10
	for name, c := range map[string]struct {
		size  int                                                         // of the output
		pause time.Duration                                               // of the client before its first write
		each  time.Duration                                               // and before each
		late  func(in *io.PipeWriter, size chan<- kubeproxy.TerminalSize) // what it sends when the cluster is gone
	}{
		"paused": {1 << 20, 30 * beat, 0, nil},
		"slow":   {1 << 20, 0, beat / 2, nil},
		"paused, input": {kubeproxy.MaxHeld + piece, 30 * beat, 0, func(in *io.PipeWriter, _ chan<- kubeproxy.TerminalSize) {
			for range 3 {
				_, _ = in.Write([]byte("late"))
				time.Sleep(beat)
			}
		}},
		"paused, end of input": {kubeproxy.MaxHeld + piece, 30 * beat, 0, func(in *io.PipeWriter, _ chan<- kubeproxy.TerminalSize) { _ = in.Close() }},
		"paused, sizes": {kubeproxy.MaxHeld + piece, 30 * beat, 0, func(_ *io.PipeWriter, size chan<- kubeproxy.TerminalSize) {
			for w := range uint16(3) {
				select {
				case size <- kubeproxy.TerminalSize{Width: 80 + w, Height: 24}:
				case <-time.After(time.Second): // nobody takes it any more
				}
				time.Sleep(beat)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			kubeproxy.SetStreamTimes(t, 0, beat, 0)
			want := bytes.Repeat([]byte("0123456789abcdef"), c.size/16)
			gone := make(chan struct{})
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, conn net.Conn) {
				defer close(gone)
				defer conn.Close() //nolint:errcheck // the end of a cluster
				answers(t, conn, 4)
				go io.Copy(io.Discard, conn) //nolint:errcheck // else its own close would drop what it sent
				const stdout, status = 3, 5
				for rest := want; len(rest) > 0; rest = rest[piece:] {
					_, _ = conn.Write(append(frame(stdout, piece), rest[:piece]...))
				}
				success := kubeproxy.StatusOf(nil)
				_, _ = conn.Write(append(frame(stdout, 1<<24), frame(status, uint32(len(success)), success...)...)) //nolint:gosec // short
				_, _ = conn.Write(frame(status, 1<<24))
			})}})
			in, typed := io.Pipe()
			sizes := make(chan kubeproxy.TerminalSize)
			var lates sync.WaitGroup
			defer func() { _ = in.Close(); lates.Wait() }()
			var got bytes.Buffer
			first := true
			out := writerFunc(func(p []byte) error {
				if first {
					first = false
					<-gone
					time.Sleep(c.pause) // what has room arrives
					if c.late != nil {
						lates.Go(func() { c.late(typed, sizes) })
					}
					time.Sleep(c.pause)
				}
				time.Sleep(c.each)
				got.Write(p)
				return nil
			})
			require.NoError(t, e.cluster(t).Exec(t.Context(), e.call(t, []string{"x"}, "stdin", "tty"), kubeproxy.Streams{Stdin: in, Stdout: out, Resize: sizes}))
			require.True(t, bytes.Equal(want, got.Bytes()), "every byte came")
		})
	}
}

// A connection is quiet when nothing came for a while and the gateway waits for more: not
// between two pieces on their way, and not while it reads no further.
func TestQuiet(t *testing.T) {
	const stdout, piece = 1, 32 << 10
	r, w := io.Pipe()
	closed := make(chan struct{})
	defer func() { close(closed); _ = r.Close(); _ = w.Close() }()
	send := func(b []byte) { _, _ = w.Write(b) }
	quiet, next := kubeproxy.QuietOf(r, closed), frame(stdout, piece)
	send(next[:1]) // returns once the gateway waits for the rest
	require.True(t, quiet())
	send(append(next[1:], make([]byte, piece)...))
	send(next[:1])
	require.False(t, quiet(), "data came")
	require.True(t, quiet())
	go func() {
		send(append(next[1:], make([]byte, piece)...))
		for {
			if _, err := w.Write(append(next, make([]byte, piece)...)); err != nil {
				return
			}
		}
	}()
	time.Sleep(50 * time.Millisecond) // it comes to its limit
	quiet()
	require.Never(t, quiet, 50*time.Millisecond, time.Millisecond, "the rest waits")
}
