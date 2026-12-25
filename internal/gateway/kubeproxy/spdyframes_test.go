package kubeproxy_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/moby/spdystream/spdy"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A control frame passes only with a length at which the package ends it where the
// check does.
func TestFrameLengths(t *testing.T) {
	answer := frame(spdyControl|2, 4, 0, 0, 0, 1)
	for name, c := range map[string]struct {
		client   bool
		before   []byte
		kind     uint32
		id       byte
		min, max uint32
	}{
		"stream":           {true, nil, 1, 1, 10, 128},
		"answer":           {false, nil, 2, 1, 4, 128},
		"reset":            {false, answer, 3, 1, 8, 8},
		"ping of a client": {true, nil, 6, 2, 4, 4},
		"ping":             {false, nil, 6, 2, 4, 4},
	} {
		for n := range uint32(600) {
			_, _, refused := kubeproxy.PassFrames(c.client, bytes.NewReader(append(c.before, frame(spdyControl|c.kind, n, 0, 0, 0, c.id)...)))
			require.Equal(t, n < c.min || n > c.max, refused, "%s of %d bytes", name, n)
		}
	}
}

// A cluster sends data on a stream it answered only, a client once all of them are open.
func TestDataOfOpenStreams(t *testing.T) {
	data := frame(1, 1, 'x')
	open := func(kind uint32, id byte) []byte {
		return append(frame(spdyControl|kind, 10, 0, 0, 0, id), make([]byte, 6)...)
	}
	for name, c := range map[string]struct {
		client bool
		sent   []byte
		goes   bool
	}{
		"cluster, answered":     {false, append(open(2, 1), data...), true},
		"cluster, not answered": {false, append(open(2, 3), data...), false},
		"client, all open":      {true, slices.Concat(open(1, 1), open(1, 3), open(1, 5), data), true},
		"client, one missing":   {true, slices.Concat(open(1, 1), open(1, 3), data), false},
	} {
		_, _, refused := kubeproxy.PassFrames(c.client, bytes.NewReader(c.sent))
		require.Equal(t, c.goes, !refused, name)
	}
}

// One answer to a ping passes, while the ping is open: the package panics at the
// second.
func TestExecPingAnswers(t *testing.T) {
	ping := func(id byte) []byte { return frame(spdyControl|6, 4, 0, 0, 0, id) }
	for name, c := range map[string]struct {
		answers []byte
		goes    bool
	}{
		"one":              {ping(1), true}, // positive control: the next ping comes
		"two":              {bytes.Repeat(ping(1), 2), false},
		"many":             {bytes.Repeat(ping(1), 40), false},
		"to no ping":       {ping(9), false},
		"ping of its own":  {append(ping(2), ping(1)...), true},
		"its own, many":    {append(bytes.Repeat(ping(2), 40), ping(1)...), true},
		"to the next ping": {append(ping(1), ping(3)...), false},
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			kubeproxy.SetStreamTimes(t, 0, 50*time.Millisecond, 0)
			next := make(chan struct{})
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, conn net.Conn) {
				f := answers(t, conn, 2)
				_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second)) // as in drainFor
				for {
					got, err := f.ReadFrame()
					if err != nil {
						return
					}
					switch ping, _ := got.(*spdy.PingFrame); {
					case ping == nil:
					case ping.Id == 1:
						_, _ = conn.Write(c.answers)
					case ping.Id == 3:
						close(next)
						return
					}
				}
			})}})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			require.ErrorIs(t, e.cluster(t).Exec(ctx, e.call(t, []string{"x"}), kubeproxy.Streams{Stdout: io.Discard}), kubeproxy.ErrTruncated)
			select {
			case <-next:
				require.True(t, c.goes, "the exec goes on")
			default:
				require.False(t, c.goes, "the exec is over")
			}
		})
	}
}

// A cluster sends outputs without end, a status of a bounded length and nothing else.
func TestExecDataBounded(t *testing.T) {
	const stdin, stdout, status, resize, longest = 1, 3, 5, 7, 64 << 10
	data := func(id uint32, n int) []byte { return append(frame(id, uint32(n)), make([]byte, n)...) } //nolint:gosec // short
	fin := func(id uint32) []byte { return frame(id, 1<<24) }
	success := kubeproxy.StatusOf(nil)
	spaces := bytes.Repeat([]byte{' '}, longest-len(success))
	padded := append(frame(status, longest-uint32(len(success)), spaces...), frame(status, uint32(len(success)), success...)...) //nolint:gosec // short
	for name, c := range map[string]struct {
		sent []byte
		goes bool
	}{
		"nothing":         {nil, true},
		"outputs":         {bytes.Repeat(data(stdout, kubeproxy.MaxClusterData), 3), true},
		"end of input":    {append(fin(stdin), fin(resize)...), true},
		"input":           {data(stdin, 1), false},
		"size":            {data(resize, 1), false},
		"unknown stream":  {data(99, 1), false},
		"long status":     {data(status, longest+1), false},
		"status in parts": {append(data(status, longest), data(status, 1)...), false},
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, conn net.Conn) {
				answers(t, conn, 4)
				_, _ = conn.Write(c.sent)
				if c.goes { // else the frame alone ends the exec
					_, _ = conn.Write(append(append(fin(stdout), padded...), fin(status)...))
				}
				drainFor(conn, 4*time.Second) // longer than the exec has: not the cluster ends it
			})}})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			s := kubeproxy.Streams{Stdin: endless{}, Stdout: io.Discard, Resize: make(chan kubeproxy.TerminalSize)}
			err := e.cluster(t).Exec(ctx, e.call(t, []string{"x"}, "stdin", "tty"), s)
			if c.goes {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, kubeproxy.ErrTruncated)
		})
	}
}

// madeUp is a run of frames of one side, some of them spoilt.
func madeUp(r *rand.Rand, client bool) []byte {
	var out, b bytes.Buffer
	f, _ := spdy.NewFramer(&b, nil)
	for i := range 3 + r.IntN(12) {
		id := spdy.StreamId(1 + 2*(i%3))
		b.Reset()
		switch kind := r.IntN(16); {
		case (i < 3 || kind == 0) && client:
			_ = f.WriteFrame(&spdy.SynStreamFrame{StreamId: id, Headers: http.Header{"streamType": {[]string{"error", "stdin", "stdout"}[i%3]}}})
		case i < 3 || kind == 0:
			_ = f.WriteFrame(&spdy.SynReplyFrame{StreamId: id, Headers: http.Header{}})
		case kind == 1:
			b.Write(frame(spdyControl|3, 8, 0, 0, 0, byte(id), 0, 0, 0, 5))
		case kind < 8:
			b.Write(frame(spdyControl|6, 4, 0, 0, 0, 1+byte(r.IntN(3)))) //nolint:gosec // 1 to 3
		case kind == 8: // any type
			b.Write(append(frame(spdyControl|r.Uint32N(10), 8), make([]byte, 8)...))
		default:
			n := r.Uint32N(300)
			b.Write(append(frame(uint32(id), n), make([]byte, n)...))
		}
		out.Write(spoil(r, b.Bytes()))
	}
	return out.Bytes()
}

// spoil changes the frame p, or not.
func spoil(r *rand.Rand, p []byte) []byte {
	switch r.IntN(20) {
	case 0:
		p[r.IntN(min(len(p), 14))] = byte(r.IntN(256)) //nolint:gosec // a byte
	case 1:
		binary.BigEndian.PutUint32(p[4:], r.Uint32N(20)) // another length
	case 2:
		return p[:r.IntN(len(p))]
	case 3, 4, 5:
		return bytes.Repeat(p, 2+r.IntN(20))
	}
	return p
}

func endOf(b []byte) int { return 8 + int(binary.BigEndian.Uint32(b[4:])&0xffffff) }

// chunks reads r in pieces of any size, as a connection does.
type chunks struct {
	r io.Reader
	n *rand.Rand
}

func (c chunks) Read(p []byte) (int, error) { return c.r.Read(p[:1+c.n.IntN(len(p))]) }

// What passes the check are for the package the same frames: it ends each where the
// check does and reads on after none.
func TestFramesAsThePackageReads(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // the same each time
	whole := 0
	for range 3000 {
		client := r.IntN(2) == 0
		sent := madeUp(r, client)
		passed, _, _ := kubeproxy.PassFrames(client, chunks{bytes.NewReader(sent), r})
		in := bytes.NewReader(passed)
		f, _ := spdy.NewFramer(nil, in)
		for rest := passed; len(rest) >= 8; rest = passed[len(passed)-in.Len():] {
			got, err := f.ReadFrame()
			read := len(rest) - in.Len()
			if err != nil {
				require.True(t, read <= endOf(rest) || len(rest) < 12, "% x", sent) // under 12: the head of one that was refused
				break
			}
			require.Equal(t, endOf(rest), read, "% x", sent)
			switch got := got.(type) {
			case *spdy.DataFrame:
				require.LessOrEqual(t, len(got.Data), 1, "the data itself waits elsewhere")
			case *spdy.SynStreamFrame, *spdy.SynReplyFrame, *spdy.RstStreamFrame, *spdy.PingFrame:
			default:
				t.Fatalf("a frame of type %T", got)
			}
			whole++
		}
	}
	require.Greater(t, whole, 5000, "the frames are not all spoilt")
}

// Whatever a cluster or a client sends, the gateway goes on and keeps nothing.
func TestMadeUpFrames(t *testing.T) {
	const runs, atMost = 300, 2 * time.Second
	kubeproxy.SetStreamTimes(t, 0, time.Millisecond, 0)
	r := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // the same each time
	var base, now runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&base)
	requireSmall := func(t *testing.T) {
		runtime.ReadMemStats(&now)
		require.Less(t, now.HeapAlloc, base.HeapAlloc+64<<20)
	}
	t.Run("cluster", func(t *testing.T) {
		noNewGoroutines(t)
		var sent []byte
		e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, c net.Conn) {
			for rest := sent; len(rest) > 0; time.Sleep(time.Millisecond) { // for a ping between
				k := min(len(rest), 512)
				_, _ = c.Write(rest[:k])
				rest = rest[k:]
			}
			_ = c.(*tls.Conn).CloseWrite()
			drain(c)
		})}})
		c, call := e.cluster(t), e.call(t, []string{"x"}, "stderr")
		for end, i := time.Now().Add(atMost), 0; i < runs && time.Now().Before(end); i++ {
			sent = madeUp(r, false)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			require.ErrorIs(t, c.Exec(ctx, call, kubeproxy.Streams{Stdout: io.Discard, Stderr: io.Discard}), kubeproxy.ErrTruncated, "% x", sent)
			cancel()
			requireSmall(t)
		}
	})
	t.Run("client", func(t *testing.T) {
		for end, i := time.Now().Add(atMost), 0; i < runs && time.Now().Before(end); i++ {
			h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
				if i%2 == 0 {
					_, _ = io.Copy(io.Discard, c.Stdin)
				}
				<-ctx.Done()
				return ctx.Err()
			})
			g := h.dial(t)
			upgradeSPDY(t, g)
			_, _ = g.Write(madeUp(r, true)) // the gateway may be gone before the last frame
			_ = g.Close()
			h.requireEnded(t, 5*time.Second)
			requireSmall(t)
		}
	})
}
