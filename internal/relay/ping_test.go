package relay

import (
	"context"
	"crypto/rand"
	"net"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A machine that is gone and closed nothing frees its slot, and the place of its
// organization, within a minute of the last ping it answered.
func TestLostClientReleasesSlot(t *testing.T) {
	t.Parallel()
	for kind := range openers {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 1, nil)
			r := c.rs[0]
			g := startH2Gateway(t, c, r)
			var dead atomic.Bool
			ws := clientOf(t, r, kind, func(srv *httptest.Server) { srv.Listener = silentListener{mortalListener{srv.Listener, &dead}} })
			answering(g.stream(t))
			echoes(t, ws, "up")

			dead.Store(true)
			start := time.Now()
			require.Eventually(t, func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.active == 0 && len(r.sshOrgs) == 0
			}, time.Minute, 50*time.Millisecond, "the places are free")
			assert.Greater(t, time.Since(start), 20*time.Second, "not before the ping had its time")
			require.NoError(t, take(t, g.results), "the gateway's stream ends")
		})
	}
}

// A client on a slow line whose answer takes 20 seconds stays.
func TestSlowPongKeepsClient(t *testing.T) {
	t.Parallel()
	for kind := range openers {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 1, nil)
			g := startH2Gateway(t, c, c.rs[0])
			c.rs[0].cfg.WebURL = webURL
			ws := openers[kind](t, c.rs[0])
			gw := g.stream(t)
			time.Sleep(pingInterval + 20*time.Second)
			output, _ := reading(ws)    // answers the ping
			time.Sleep(8 * time.Second) // past the time of the answer
			require.NoError(t, gw.Write([]byte("still here")))
			require.NoError(t, gw.Close(ReasonClosed))
			assert.Equal(t, "still here", string(take(t, output)))
		})
	}
}

// A client that is there and whose input the program does not take hears that,
// not that the session ended; the slot is free on both replicas.
func TestBlockedInputTellsReason(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 2, func(_ int, r *Relay) { r.cfg.WebURL, r.ping = webURL, 3*time.Second })
			g := startH2Gateway(t, c, c.rs[bridge])
			ws := openers["terminal"](t, c.rs[0])
			g.stream(t) // never reads
			end := make(chan error, 1)
			go func() {
				for {
					if _, _, err := ws.Read(context.Background()); err != nil {
						end <- err
						return
					}
				}
			}()
			// more than the gateway takes, and little enough for the buffers on the
			// way: the client library cannot answer a ping while a write waits
			chunk := make([]byte, pipeFrameBytes)
			_, _ = rand.Read(chunk) // zeros would be compressed to nothing
			for range (5 << 20) / pipeFrameBytes {
				require.NoError(t, toWS(ws)(chunk))
			}

			var ce websocket.CloseError
			select {
			case err := <-end:
				require.ErrorAs(t, err, &ce)
			case <-time.After(fillTime):
				t.Fatal("the client is not told")
			}
			assert.Equal(t, [2]any{websocket.StatusCode(1011), "input_blocked"}, [2]any{ce.Code, ce.Reason})
			streamsAre(t, c.rs[0], 0, released, "the slot is free")
			require.NoError(t, take(t, g.results), "the gateway's stream ends")
			streamsAre(t, c.rs[bridge], 0, released, "the slot of the bridge is free")
		})
	}
}

// A client that does not answer a ping while nothing of its input waits lost the
// connection: it hears neither that the session ended nor that the program does
// not read. An SSH client never hears the latter.
func TestUnansweredPingIsLostConnection(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind  string
		reads bool // the program takes the input
	}{"terminal": {"terminal", true}, "ssh": {"ssh", true}, "ssh, input blocked": {"ssh", false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 1, func(_ int, r *Relay) { r.cfg.WebURL, r.ping = webURL, 2*time.Second })
			g := startH2Gateway(t, c, c.rs[0])
			ws := openers[tc.kind](t, c.rs[0])
			if gw := g.stream(t); tc.reads {
				answering(gw)
				echoes(t, ws, "up")
			} else {
				go sendUnread(ws)
			}
			require.NoError(t, take(t, g.results), "the ping ends the stream") // nobody reads ws until then
			for {
				if _, _, err := ws.Read(context.Background()); err != nil {
					assert.EqualValues(t, -1, websocket.CloseStatus(err), "no close frame: %v", err)
					return
				}
			}
		})
	}
}

// A machine that is gone in the middle of a message while its input waits holds
// neither the connection nor the goroutines of its request.
func TestLostClientWithBlockedInput(t *testing.T) {
	t.Parallel()
	for kind := range openers {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 1, func(_ int, r *Relay) { r.ping = 5 * time.Second })
			g := startH2Gateway(t, c, c.rs[0])
			var dead atomic.Bool
			var ln *countedListener
			ws := clientOf(t, c.rs[0], kind, func(srv *httptest.Server) {
				ln = &countedListener{Listener: silentListener{mortalListener{srv.Listener, &dead}}}
				srv.Listener = ln
			})
			g.stream(t) // never reads
			_, probes := reading(ws)
			go sendUnread(ws)
			probed(t, probes)

			dead.Store(true)
			streamsAre(t, c.rs[0], 0, 15*time.Second, "the slot is free")
			require.Eventually(t, func() bool { return ln.open.Load() == 0 }, 15*time.Second, 20*time.Millisecond, "the connection is closed")
		})
	}
}

// silentListener accepts connections of machines that vanish once dead is set:
// nothing comes from them, and what is sent to them goes nowhere.
type silentListener struct{ mortalListener }

func (l silentListener) Accept() (net.Conn, error) {
	conn, err := l.mortalListener.Accept()
	if err != nil {
		return nil, err
	}
	return silentConn{conn.(*mortalConn)}, nil
}

type silentConn struct{ *mortalConn }

// Read drops what comes once dead is set and keeps the deadline of the connection.
func (c silentConn) Read(b []byte) (int, error) {
	for {
		if n, err := c.Conn.Read(b); err != nil || !c.dead.Load() {
			return n, err
		}
	}
}

func (c silentConn) Write(b []byte) (int, error) {
	if c.dead.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// clientOf opens a stream of kind on r through a server that tune changes before
// it starts.
func clientOf(t *testing.T, r *Relay, kind string, tune func(srv *httptest.Server)) *websocket.Conn {
	t.Helper()
	r.cfg.WebURL = webURL
	h := sshRoute(r, &cli)
	if kind == "terminal" {
		h = serveWS(t, r, &member).Config.Handler
	}
	srv := httptest.NewUnstartedServer(h)
	tune(srv)
	srv.Start()
	t.Cleanup(srv.Close)
	if kind == "terminal" {
		return mustDial(t, srv, "/api/terminal?resource=db")
	}
	return mustSSH(t, srv, uuid.New())
}
