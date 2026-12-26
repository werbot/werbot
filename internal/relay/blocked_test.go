package relay

import (
	"context"
	"crypto/rand"
	"net"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noPing keeps the ping, which also notices a lost client, out of a test.
const noPing = time.Hour

// A client that reads everything and whose input the gateway does not take:
// nothing moves on its connection, and once it disconnected its slot is free
// on both replicas.
func TestBlockedInputReleasesSlot(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		for kind, open := range openers {
			t.Run(layout+"/"+kind, func(t *testing.T) {
				t.Parallel()
				c := newCluster(t, 2, func(_ int, r *Relay) { r.cfg.WebURL, r.ping = webURL, noPing })
				g := startH2Gateway(t, c, c.rs[bridge])
				ws := open(t, c.rs[0])
				g.stream(t) // never reads
				_, probes := reading(ws)
				flood(toWS(ws))
				probed(t, probes)
				require.EqualValues(t, 1, streams(t, c.rs[0]), "the client holds a slot")

				require.NoError(t, ws.CloseNow())
				streamsAre(t, c.rs[0], 0, released, "the slot is free")
				require.NoError(t, take(t, g.results), "the gateway's stream ends")
				streamsAre(t, c.rs[bridge], 0, released, "the slot of the bridge is free")
			})
		}
	}
}

// The probes do not cut a connected client whose input waits, not even one
// that takes nothing meanwhile: afterwards all input arrives, and the output
// has nothing added.
func TestProbesKeepClient(t *testing.T) {
	t.Parallel()
	const pause = 8 * time.Second // more than a WebSocket control frame may wait
	for kind := range openers {
		for name, takes := range map[string]bool{"client reads": true, "client takes nothing": false} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				t.Parallel()
				c := newCluster(t, 1, func(_ int, r *Relay) { r.ping = noPing })
				g := startH2Gateway(t, c, c.rs[0])
				ws, hold := heldClient(t, c.rs[0], kind)
				gw := g.stream(t)
				output, probes := reading(ws)
				go sendUnread(ws)
				probed(t, probes)
				hold.Store(!takes)
				time.Sleep(pause)
				hold.Store(false)
				readUnread(t, gw)
				require.NoError(t, gw.Write([]byte("done")))
				require.NoError(t, gw.Close(ReasonClosed))
				assert.Equal(t, "done", string(take(t, output)))
			})
		}
	}
}

// A client whose input flows, or flows again, gets nothing but the output.
func TestFlowingInputIsNotProbed(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, nil)
	g := startH2Gateway(t, c, c.rs[0])
	ws := openers["ssh"](t, c.rs[0])
	gw := g.stream(t)
	flows := func() {
		for start := time.Now(); time.Since(start) < 5*blockedProbe/2; time.Sleep(blockedProbe / 10) {
			send(t, ws, websocket.MessageBinary, "in")
			require.Equal(t, "in", readData(t, gw))
			require.NoError(t, gw.Write([]byte("out")))
			_, got := recv(t, ws)
			require.Equal(t, "out", got)
		}
	}
	flows()

	go sendUnread(ws)
	ctx, cancel := context.WithTimeout(t.Context(), fillTime)
	defer cancel()
	typ, probe, err := ws.Read(ctx)
	require.NoError(t, err)
	require.Empty(t, probe, "the blocked client is probed")
	require.Equal(t, websocket.MessageBinary, typ, "an SSH client takes no other type")
	readUnread(t, gw)
	require.NoError(t, gw.Write([]byte("again")))
	for got := ""; got != "again"; {
		_, got = recv(t, ws)
	}
	flows()
}

// The slot stays taken until the gateway stream was closed, also when two
// sides close the stream at once.
func TestSlotOutlivesGatewayStream(t *testing.T) {
	t.Parallel()
	r, _ := idleRelay(t, nil)
	require.NoError(t, r.acquire(slot{kind: slotWeb}))
	gw := &slowClose{closing: make(chan struct{}), closed: make(chan struct{})}
	s := &stream{Pipe: gw, r: r, kind: slotWeb, done: make(chan struct{})}
	first := make(chan error, 1)
	go func() { first <- s.Close(ReasonClosed) }()
	take(t, gw.closing)

	require.NoError(t, s.Close(ReasonClosed))
	assert.EqualValues(t, 1, streams(t, r), "the gateway stream still ends")
	close(gw.closed)
	require.NoError(t, take(t, first))
	assert.Zero(t, streams(t, r))
}

// slowClose is a Pipe whose Close lasts until closed.
type slowClose struct {
	Pipe
	closing, closed chan struct{}
}

func (p *slowClose) Close(string) error {
	close(p.closing)
	<-p.closed
	return nil
}

// unread is more than a gateway that does not read takes: 4 MiB for a stream.
const unread = 6 << 20

func sendUnread(ws *websocket.Conn) {
	write, chunk := toWS(ws), make([]byte, pipeFrameBytes)
	_, _ = rand.Read(chunk) // zeros would be compressed to nothing
	for range unread / pipeFrameBytes {
		if write(chunk) != nil {
			return
		}
	}
}

func readUnread(t *testing.T, gw Pipe) {
	t.Helper()
	for got := 0; got < unread; {
		got += len(readData(t, gw))
	}
}

// probed waits for the proof that input is blocked: a client whose own writes
// stopped for a while may only be faster than a busy machine passes them on. It
// does not end the test, which then shows what else goes wrong without a probe.
func probed(t *testing.T, probes *atomic.Int64) {
	t.Helper()
	assert.Eventually(t, func() bool { return probes.Load() > 0 }, fillTime, 20*time.Millisecond, "the blocked client is probed")
}

// reading reads ws to its end and then sends all it got; it counts the probes.
func reading(ws *websocket.Conn) (<-chan []byte, *atomic.Int64) {
	out, probes := make(chan []byte, 1), new(atomic.Int64)
	go func() {
		var got []byte
		for {
			typ, b, err := ws.Read(context.Background())
			if err != nil {
				out <- got
				return
			}
			if typ == websocket.MessageBinary && len(b) == 0 {
				probes.Add(1)
			}
			got = append(got, b...)
		}
	}()
	return out, probes
}

// heldClient opens a stream of kind on r whose client takes nothing while the
// returned flag is set, like one with a full receive window.
func heldClient(t *testing.T, r *Relay, kind string) (*websocket.Conn, *atomic.Bool) {
	t.Helper()
	hold := new(atomic.Bool)
	r.cfg.WebURL = webURL
	h := sshRoute(r, &cli)
	if kind == "terminal" {
		h = serveWS(t, r, &member).Config.Handler
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = heldListener{srv.Listener, hold}
	srv.Start()
	t.Cleanup(srv.Close)
	if kind == "terminal" {
		return mustDial(t, srv, "/api/terminal?resource=db"), hold
	}
	return mustSSH(t, srv, uuid.New()), hold
}

type heldListener struct {
	net.Listener
	hold *atomic.Bool
}

func (l heldListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	return &heldConn{Conn: conn, hold: l.hold, closed: make(chan struct{})}, err
}

// heldConn blocks a Write while hold is set, until Close.
type heldConn struct {
	net.Conn
	hold   *atomic.Bool
	once   sync.Once
	closed chan struct{}
}

func (c *heldConn) Write(b []byte) (int, error) {
	for c.hold.Load() {
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		case <-time.After(20 * time.Millisecond):
		}
	}
	return c.Conn.Write(b)
}

func (c *heldConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}
