package relay

import (
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	relayv1 "github.com/werbot/werbot/gen/werbot/relay/v1"
	"github.com/werbot/werbot/gen/werbot/relay/v1/relayv1connect"
	"github.com/werbot/werbot/internal/platform/httpserver"
)

// h2Gateway is a gateway whose streams reach a replica over one real HTTP/2
// connection, so they block like in production: a memPipe has no flow control.
// The frames are those of RelayService, the limits those of the tunnel server.
type h2Gateway struct {
	*fakeGateway // hears the tickets, bridges none; results is what Bridge returned
	streams      chan *framePipe
	cut          func()      // drops the gateway's connection
	dead         atomic.Bool // its machine is gone: the connection stays open and nothing passes it
}

// bridgeService serves the gateway side of r.Bridge.
type bridgeService struct {
	r *Relay
	g *fakeGateway
}

func (h bridgeService) Pipe(ctx context.Context, st *connect.BidiStream[relayv1.PipeRequest, relayv1.PipeResponse]) error {
	first, err := st.Receive()
	if err != nil {
		return err
	}
	err = h.r.Bridge(WithCaller(ctx, h.g.tk.org, h.g.tk.inst), uuid.MustParse(first.GetFrame().GetTicketId()), servedPipe(ctx, st))
	h.g.results <- err
	return err
}

func startH2Gateway(t *testing.T, c *cluster, via *Relay) *h2Gateway {
	t.Helper()
	g := startGateway(t, c, nil)
	mux := http.NewServeMux()
	path, h := relayv1connect.NewRelayServiceHandler(bridgeService{via, g})
	mux.Handle(path, httpserver.KeepWriter(h))
	h2 := &h2Gateway{fakeGateway: g, streams: make(chan *framePipe, 16)}
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = mortalListener{srv.Listener, &h2.dead}
	srv.EnableHTTP2 = true
	srv.Config.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 256 << 10, MaxReceiveBufferPerConnection: 64 << 20, MaxReadFrameSize: 16 << 10}
	srv.StartTLS()
	h2.cut = srv.CloseClientConnections
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := relayv1connect.NewRelayServiceClient(srv.Client(), srv.URL)
	go func() {
		for {
			select {
			case id := <-g.ids:
				h2.streams <- openStream(ctx, client, id)
			case <-ctx.Done():
				return
			}
		}
	}()
	return h2
}

// mortalListener accepts connections that pass nothing once dead is set.
type mortalListener struct {
	net.Listener
	dead *atomic.Bool
}

func (l mortalListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &mortalConn{Conn: conn, dead: l.dead, closed: make(chan struct{})}, nil
}

type mortalConn struct {
	net.Conn
	dead   *atomic.Bool
	once   sync.Once
	closed chan struct{}
}

func (c *mortalConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.dead.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return n, err
}

func (c *mortalConn) Write(b []byte) (int, error) {
	if c.dead.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(b)
}

func (c *mortalConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// openStream opens the gateway's stream for ticket id; a failure to is the
// first Read's error.
func openStream(ctx context.Context, client relayv1connect.RelayServiceClient, id uuid.UUID) *framePipe {
	cs := client.Pipe(ctx)
	_ = cs.Send(&relayv1.PipeRequest{Frame: &relayv1.PipeFrame{Frame: &relayv1.PipeFrame_TicketId{TicketId: id.String()}}})
	return &framePipe{
		recv: func() (*relayv1.PipeFrame, error) { m, err := cs.Receive(); return m.GetFrame(), err },
		send: func(f *relayv1.PipeFrame) error { return cs.Send(&relayv1.PipeRequest{Frame: f}) },
	}
}

// stream is the gateway's end of the next stream.
func (g *h2Gateway) stream(t *testing.T) *framePipe {
	t.Helper()
	return take(t, g.streams)
}

// answering answers every frame of gw before it reads the next one, so a
// client that does not read stops it from reading too, and counts them.
func answering(gw Pipe) *atomic.Int64 {
	var n atomic.Int64
	go func() {
		for {
			d, _, _, _, err := gw.Read()
			if err != nil || gw.Write(d) != nil {
				return
			}
			n.Add(1)
		}
	}()
	return &n
}

// flood sends with write until it fails, and counts the frames.
func flood(write func([]byte) error) *atomic.Int64 {
	var n atomic.Int64
	go func() {
		chunk := make([]byte, 32<<10)
		_, _ = rand.Read(chunk) // zeros would be compressed to nothing
		for write(chunk) == nil {
			n.Add(1)
		}
	}()
	return &n
}

// toWS writes binary messages to ws.
func toWS(ws *websocket.Conn) func([]byte) error {
	return func(b []byte) error { return ws.Write(context.Background(), websocket.MessageBinary, b) }
}

// fillTime bounds the wait for full buffers: the kernel takes 4 to 18 MiB on the
// way, which took up to 12 s beside other race tests on 8 cores.
const fillTime = time.Minute

// stalled waits until something was sent and none of counts moved for a while.
func stalled(t *testing.T, counts ...*atomic.Int64) {
	t.Helper()
	total := func() (sum int64) {
		for _, n := range counts {
			sum += n.Load()
		}
		return sum
	}
	last, since := total(), time.Now()
	require.Eventually(t, func() bool {
		if n := total(); n != last {
			last, since = n, time.Now()
		}
		return last > 0 && time.Since(since) > 500*time.Millisecond
	}, fillTime, 20*time.Millisecond, "every buffer on the way is full")
}

// openers open a WebSocket of each kind on r.
var openers = map[string]func(*testing.T, *Relay) *websocket.Conn{
	"ssh": func(t *testing.T, r *Relay) *websocket.Conn { return mustSSH(t, serveSSH(t, r, &cli), uuid.New()) },
	"terminal": func(t *testing.T, r *Relay) *websocket.Conn {
		return mustDial(t, serveWS(t, r, &member), "/api/terminal?resource=db")
	},
}

// echoes checks that the stream of ws to an answering gateway works.
func echoes(t *testing.T, ws *websocket.Conn, msg string) {
	t.Helper()
	send(t, ws, websocket.MessageBinary, msg)
	_, got := recv(t, ws)
	require.Equal(t, msg, got)
}

// streamsAre waits up to d until r holds want slots.
func streamsAre(t *testing.T, r *Relay, want int64, d time.Duration, msg string) {
	t.Helper()
	require.Eventually(t, func() bool { return streams(t, r) == want }, d, 20*time.Millisecond, msg)
}

// stopping stops replica i. The returned function waits until its server has ended
// and says how long that took: every stream closed or given up, every connection of
// another replica gone. The removal of its row comes after that and has a limit of
// its own, which it can need when the database stands still.
func (c *cluster) stopping(t *testing.T, i int) (ended func() time.Duration) {
	t.Helper()
	start, stopped := time.Now(), make(chan error, 1)
	go func() { stopped <- c.stops[i]() }()
	return func() time.Duration {
		t.Helper()
		require.Eventually(t, c.lns[i].ended, wait, 10*time.Millisecond, "the server ended")
		took := time.Since(start)
		require.NoError(t, take(t, stopped))
		assert.Less(t, time.Since(start)-took, 7*time.Second, "the row has 5 s")
		return took
	}
}

// countedListener counts its open connections.
type countedListener struct {
	net.Listener
	closed atomic.Bool
	open   atomic.Int64
}

func (l *countedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.open.Add(1)
	return &countedConn{Conn: conn, gone: sync.OnceFunc(func() { l.open.Add(-1) })}, nil
}

func (l *countedListener) Close() error {
	l.closed.Store(true)
	return l.Listener.Close()
}

// ended tells whether the shutdown of the server is over: it closes the listener
// first and then waits for the connections.
func (l *countedListener) ended() bool { return l.closed.Load() && l.open.Load() == 0 }

type countedConn struct {
	net.Conn
	gone func()
}

func (c *countedConn) Close() error {
	defer c.gone()
	return c.Conn.Close()
}
