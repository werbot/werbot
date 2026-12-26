package relay

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

// released bounds the return of a slot: a close may wait httpserver.CloseLimit
// on each of two replicas, and a loaded machine needs a little longer.
const released = 2*httpserver.CloseLimit + 2*time.Second

// layouts names the replica that bridges the gateway; the client is on 0.
var layouts = map[string]int{"one replica": 0, "two replicas": 1}

// A client that sends and never reads blocks its stream both ways. Once it
// disconnected, its slot is free on both replicas, and another stream over the
// same connections goes on.
func TestStalledClientReleasesSlot(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		for kind, open := range openers {
			t.Run(layout+"/"+kind, func(t *testing.T) {
				t.Parallel()
				c := newCluster(t, 2, func(_ int, r *Relay) { r.cfg.WebURL = webURL })
				g := startH2Gateway(t, c, c.rs[bridge])
				good := open(t, c.rs[0])
				answering(g.stream(t))
				echoes(t, good, "before")

				ws := open(t, c.rs[0])
				answered := answering(g.stream(t))
				echoes(t, ws, "up")
				stalled(t, flood(toWS(ws)), answered)
				require.EqualValues(t, 2, streams(t, c.rs[0]), "the stalled client holds a slot")

				require.NoError(t, ws.CloseNow())
				streamsAre(t, c.rs[0], 1, released, "the slot is free")
				require.NoError(t, take(t, g.results), "the gateway's stream ends")
				streamsAre(t, c.rs[bridge], 1, released, "the slot of the bridge is free")
				echoes(t, good, "after")
			})
		}
	}
}

// The same client, still connected, loses its slot after an unanswered ping.
func TestStalledClientPingReleasesSlot(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 2, func(_ int, r *Relay) { r.ping = 2 * time.Second })
			g := startH2Gateway(t, c, c.rs[bridge])
			ws := openers["ssh"](t, c.rs[0])
			answered := answering(g.stream(t))
			echoes(t, ws, "up")
			stalled(t, flood(toWS(ws)), answered)

			streamsAre(t, c.rs[0], 0, 2*c.rs[0].ping+released, "the slot is free")
			require.NoError(t, take(t, g.results), "the gateway's stream ends")
			streamsAre(t, c.rs[bridge], 0, released, "the slot of the bridge is free")
		})
	}
}

// Exec and Stream have no WebSocket: their Close ends a stream whose gateway
// takes no data.
func TestStalledGatewayReleasesSlot(t *testing.T) {
	t.Parallel()
	kinds := map[string]func(*testing.T, *Relay) (write func([]byte) error, end func()){
		"exec": func(t *testing.T, r *Relay) (func([]byte) error, func()) {
			p, err := r.Exec(context.Background(), agent, "srv", "cat", nil)
			require.NoError(t, err)
			return p.Write, func() { _ = p.Close(ReasonClosed) }
		},
		"stream": func(t *testing.T, r *Relay) (func([]byte) error, func()) {
			conn, err := r.Stream(context.Background(), agent, "pg1", "")
			require.NoError(t, err)
			return func(b []byte) error { _, err := conn.Write(b); return err }, func() { _ = conn.Close() }
		},
	}
	for layout, bridge := range layouts {
		for kind, open := range kinds {
			t.Run(layout+"/"+kind, func(t *testing.T) {
				t.Parallel()
				c := newCluster(t, 2, nil)
				g := startH2Gateway(t, c, c.rs[bridge])
				write, end := open(t, c.rs[0])
				require.NoError(t, write([]byte("up")))
				require.Equal(t, "up", readData(t, g.stream(t)))
				stalled(t, flood(write)) // the gateway reads no more
				require.EqualValues(t, 1, streams(t, c.rs[0]))

				start := time.Now()
				within(t, func() any { end(); return nil })
				assert.Less(t, time.Since(start), httpserver.CloseLimit+time.Second, "Close returns")
				streamsAre(t, c.rs[0], 0, released, "the slot is free")
				require.NoError(t, take(t, g.results), "the gateway's stream ends")
				streamsAre(t, c.rs[bridge], 0, released, "the slot of the bridge is free")
			})
		}
	}
}

// A gateway that ends a stream without reading it ends the client's blocked
// write too: the client gets the reason, and both slots are free.
func TestGatewayCloseEndsBlockedWrite(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 2, nil)
			g := startH2Gateway(t, c, c.rs[bridge])
			p, err := c.rs[0].Exec(context.Background(), agent, "srv", "cat", nil)
			require.NoError(t, err)
			gw := g.stream(t)
			stalled(t, flood(p.Write))

			require.NoError(t, gw.Close(ReasonDenied))
			assert.Equal(t, ReasonDenied, readClose(t, p))
			streamsAre(t, c.rs[0], 0, released, "the slot is free")
			require.NoError(t, take(t, g.results), "the gateway's stream ends")
			streamsAre(t, c.rs[bridge], 0, released, "the slot of the bridge is free")
		})
	}
}

// The gateway hears the reason of a Close that detach overtook, else "closed".
func TestDetachSendsCloseReason(t *testing.T) {
	t.Parallel()
	r, _ := idleRelay(t, nil)
	for want, reason := range map[string]*string{ReasonError: new(ReasonError), ReasonClosed: nil} {
		require.NoError(t, r.acquire(slot{kind: slotWeb}))
		gw, peer := memPair()
		s := &stream{Pipe: gw, r: r, kind: slotWeb, done: make(chan struct{})}
		s.reason.Store(reason) // Close set it and has not sent it yet
		s.detach()
		assert.Equal(t, want, readClose(t, peer))
		assert.ErrorIs(t, s.Write([]byte("late")), errPipeClosed)
	}
	assert.Zero(t, streams(t, r))
}

// A stopping replica ends every stream at once: neither a client that stopped
// reading nor one that also keeps sending holds back its shutdown, or the
// close of another client.
func TestStalledClientsDoNotDelayShutdown(t *testing.T) {
	t.Parallel()
	const limit = 5 * time.Second // what Run gives its server
	for name, l := range map[string]struct{ bridge, stop int }{
		"one replica":            {0, 0},
		"replica of the clients": {1, 0},
		"replica of the gateway": {1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 2, nil)
			g := startH2Gateway(t, c, c.rs[l.bridge])
			open := func() (*websocket.Conn, *framePipe) {
				ws := openers["ssh"](t, c.rs[0])
				gw := g.stream(t)
				require.NoError(t, gw.Write([]byte("up")))
				_, got := recv(t, ws)
				require.Equal(t, "up", got)
				return ws, gw
			}
			_, gw := open() // never reads
			stalled(t, flood(gw.Write))
			loud, gw := open()
			stalled(t, flood(toWS(loud)), answering(gw))
			good, _ := open()

			start := time.Now()
			ended := c.stopping(t, l.stop)
			code, reason := closed(t, good)
			assert.Equal(t, [2]any{websocket.StatusInternalError, ReasonError}, [2]any{code, reason})
			assert.Less(t, time.Since(start), httpserver.CloseLimit/2, "the other client hears of it at once")
			assert.Less(t, ended(), limit, "the replica stopped")
			if l.stop == 0 {
				assert.Zero(t, streams(t, c.rs[0]), "after its streams ended")
			}
			for range 3 { // the tunnel server of the gateway waits for every Bridge
				require.NoError(t, take(t, g.results))
			}
			drained(t, c.rs...)
		})
	}
}

// The same for a stream alone on the connection between the replicas, blocked
// both ways: no other stream moves there that could wake its write.
func TestStalledStreamAloneEnds(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*testing.T, *cluster, *h2Gateway) (ended func() time.Duration){
		"replica of the gateway stops": func(t *testing.T, c *cluster, _ *h2Gateway) func() time.Duration { return c.stopping(t, 1) },
		"gateway is lost": func(t *testing.T, _ *cluster, g *h2Gateway) func() time.Duration {
			within(t, func() any { g.cut(); return nil })
			return func() time.Duration { return 0 }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 2, nil)
			g := startH2Gateway(t, c, c.rs[1])
			p, err := c.rs[0].Exec(context.Background(), agent, "srv", "cat", nil)
			require.NoError(t, err)
			gw := g.stream(t)
			stalled(t, flood(p.Write), flood(gw.Write))
			require.EqualValues(t, 1, streams(t, c.rs[1]))

			start := time.Now()
			ended := end(t, c, g)
			require.NoError(t, take(t, g.results))
			assert.Less(t, time.Since(start), httpserver.CloseLimit+time.Second, "the gateway's stream ended")
			assert.Less(t, ended(), httpserver.CloseLimit+time.Second, "the replica stopped")
			drained(t, c.rs...)
		})
	}
}

// Only a close starts the limit: a client that reads slowly, with pauses longer
// than httpserver.CloseLimit, gets everything the gateway sent and its reason.
func TestSlowClientKeepsItsStream(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			const size = 6 << 20 // more than the buffers on the way hold
			c := newCluster(t, 2, nil)
			g := startH2Gateway(t, c, c.rs[bridge])
			ws := openers["ssh"](t, c.rs[0])
			gw := g.stream(t)
			sent := make(chan error, 1)
			go func() {
				if err := gw.Write(make([]byte, size)); err != nil {
					sent <- err
					return
				}
				sent <- gw.Close(ReasonClosed)
			}()

			got := 0
			for got < size {
				if got%(2<<20) == 0 { // three times
					time.Sleep(httpserver.CloseLimit * 5 / 4)
				}
				_, b := recv(t, ws)
				got += len(b)
			}
			require.NoError(t, take(t, sent))
			code, reason := closed(t, ws)
			assert.Equal(t, [2]any{websocket.StatusNormalClosure, ReasonClosed}, [2]any{code, reason})
			require.NoError(t, take(t, g.results))
			drained(t, c.rs...)
		})
	}
}

// The close of the gateway waits behind data a slow client has not read, here
// for a window with no room left for it, and still arrives.
func TestSlowClientGetsCloseBehindFullWindow(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 2, nil)
	g := startH2Gateway(t, c, c.rs[1])
	p, err := c.rs[0].Terminal(context.Background(), nobody, "web1", 80, 24)
	require.NoError(t, err)
	gw := g.stream(t)
	// two frames and their 13 bytes of headers each leave 6 of the 64 KiB window
	frame := make([]byte, 32<<10-16)
	for range 3 {
		require.NoError(t, gw.Write(frame))
	}
	require.NoError(t, gw.Close(ReasonClosed))
	require.Len(t, readData(t, p), len(frame))
	time.Sleep(httpserver.CloseLimit * 3 / 2) // the client pauses while the close waits
	for range 2 {
		require.Len(t, readData(t, p), len(frame))
	}
	assert.Equal(t, ReasonClosed, readClose(t, p))
	require.NoError(t, take(t, g.results))
	drained(t, c.rs...)
}
