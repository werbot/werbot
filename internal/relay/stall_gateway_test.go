package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

// A client that closes right after an upload larger than the gateway's window
// (4 MiB) loses nothing of it: the slow gateway gets every byte, then closed.
func TestStreamCloseDeliversUpload(t *testing.T) {
	t.Parallel()
	for name, l := range map[string]struct {
		bridge int
		pause  time.Duration // of the gateway when the client closed
	}{
		"one replica":  {0, httpserver.CloseLimit * 3 / 2}, // Stream's Close waits for the last frame before the limit starts
		"two replicas": {1, httpserver.CloseLimit / 4},     // the rest is in the buffers of the bridge, which waits once
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 2, nil)
			g := startH2Gateway(t, c, c.rs[l.bridge])
			conn, err := c.rs[0].Stream(context.Background(), agent, "pg1", "")
			require.NoError(t, err)
			gw := g.stream(t)
			data := make([]byte, 4<<20+512<<10)
			_, _ = rand.Read(data) // zeros would be compressed to nothing
			closed := make(chan error, 1)
			go func() {
				if _, err := conn.Write(data); err != nil {
					closed <- err
					return
				}
				closed <- conn.Close()
			}()

			var got []byte
			for slow := 20; ; { // frames after the client closed
				select { // before Read, which gives window back to the last frame
				case err := <-closed:
					require.NoError(t, err)
					closed = nil
					time.Sleep(l.pause)
				default:
				}
				d, _, _, _, err := gw.Read()
				if err != nil {
					assert.Equal(t, ReasonClosed, reasonOf(err))
					break
				}
				got = append(got, d...)
				if closed == nil {
					slow--
				}
				if slow > 0 {
					time.Sleep(100 * time.Millisecond)
				}
			}
			assert.Equal(t, len(data), len(got), "bytes")
			assert.True(t, bytes.Equal(data, got), "the bytes are the client's")
			require.NoError(t, take(t, g.results))
			drained(t, c.rs...)
		})
	}
}

// A gateway whose machine is gone during an upload takes neither data nor the
// reset of the stream, and nothing tells the server so: its replica stops in
// time anyway.
func TestDeadGatewayDoesNotDelayShutdown(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 2, nil)
			g := startH2Gateway(t, c, c.rs[bridge])
			p, err := c.rs[0].Exec(context.Background(), agent, "srv", "cat", nil)
			require.NoError(t, err)
			require.NoError(t, p.Write([]byte("up")))
			gw := g.stream(t)
			require.Equal(t, "up", readData(t, gw))
			go closeReason(gw) // takes the data until the machine is gone
			sent := flood(p.Write)
			require.Eventually(t, func() bool { return sent.Load() > 8 }, wait, time.Millisecond)
			g.dead.Store(true)
			stalled(t, sent)

			start := time.Now()
			within(t, func() any { return c.stops[bridge]() })
			assert.Less(t, time.Since(start), 5*time.Second, "the replica stopped")
			require.EqualValues(t, 1, streams(t, c.rs[bridge]), "the connection still holds the slot")
			g.cut()
			drained(t, c.rs...)
		})
	}
}
