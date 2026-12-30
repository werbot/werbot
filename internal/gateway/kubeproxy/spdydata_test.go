package kubeproxy_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// Flags of a data frame, where frame has its length.
const flagFin = 1 << 24

func pattern(n int) []byte { return bytes.Repeat([]byte("0123456789abcde\n"), n/16+1)[:n] }

// The package reads a byte for each piece of data, the last with the end of the stream if
// the frame has one; the data itself waits, in order and in pieces of maxPiece at most.
func TestDataInPieces(t *testing.T) {
	const piece, stdout = 128 << 10, 1
	answer := append(frame(spdyControl|2, 10, 0, 0, 0, stdout), make([]byte, 6)...)
	for n, pieces := range map[int]int{1: 1, piece: 1, piece + 1: 2, 3 * piece: 3} {
		for _, flags := range []uint32{0, flagFin} {
			want := pattern(n)
			passed, data, refused := kubeproxy.PassFrames(false, bytes.NewReader(slices.Concat(answer, frame(stdout, flags|uint32(n)), want))) //nolint:gosec // short
			require.False(t, refused)
			require.True(t, bytes.Equal(want, slices.Concat(data[stdout]...)), n)
			require.Len(t, data[stdout], pieces)
			for _, d := range data[stdout] {
				require.LessOrEqual(t, len(d), piece)
			}
			heads := bytes.Repeat(frame(stdout, 1, 0), pieces-1)
			require.Equal(t, append(heads, frame(stdout, flags|1, 0)...), passed[len(answer):], "%d bytes, flags %x", n, flags)
		}
	}
}

// A side that ends its streams again and again leaves nothing behind.
func TestEndsRepeated(t *testing.T) { require.Equal(t, 2, kubeproxy.EndedAfter(1000)) }

// The last data may come in the frame that ends its stream, however long that is.
func TestLastFrameHasData(t *testing.T) {
	t.Run("cluster", func(t *testing.T) {
		const stdout, status, longest = 1, 3, kubeproxy.MaxClusterData
		noNewGoroutines(t)
		want, success := pattern(longest), kubeproxy.StatusOf(nil)
		e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(switched, func(_ *http.Request, c net.Conn) {
			answers(t, c, 2)
			_, _ = c.Write(slices.Concat(frame(stdout, flagFin|longest), want, frame(status, flagFin|uint32(len(success)), success...))) //nolint:gosec // short
			drainFor(c, 4*time.Second)
		})}})
		var out bytes.Buffer
		require.NoError(t, e.cluster(t).Exec(t.Context(), e.call(t, []string{"x"}), kubeproxy.Streams{Stdout: &out}))
		require.True(t, bytes.Equal(want, out.Bytes()), "every byte came")
	})
	t.Run("client", func(t *testing.T) {
		want, got := pattern(128<<10), make(chan []byte, 1)
		h := newHalf(t, func(_ context.Context, c *kubetest.Command) error {
			b, err := io.ReadAll(c.Stdin)
			got <- b
			return err
		})
		g := h.dial(t)
		c := upgradeSPDY(t, g)
		in := openStream(t, c, "stdin")
		openStream(t, c, "stdout")
		openStream(t, c, "error")
		require.NoError(t, in.WriteData(want, true))
		select {
		case b := <-got:
			require.True(t, bytes.Equal(want, b), "every byte came")
		case <-time.After(5 * time.Second):
			t.Fatal("the input did not end")
		}
		require.NoError(t, g.Close())
		h.requireEnded(t, 3*time.Second)
	})
}
