package kubeproxy_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/spdystream"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/websocket"

	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// half is the server half of the streams alone.
type half struct {
	addr  string
	end   context.CancelFunc // ends the session, as the pipeline does
	ended chan struct{}      // the handler of the one request returned
}

// newHalf serves one request, whose command is run.
func newHalf(t *testing.T, run func(ctx context.Context, c *kubetest.Command) error) *half {
	t.Helper()
	noNewGoroutines(t)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	h := &half{end: cancel, ended: make(chan struct{})}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(h.ended)
		kubetest.Exec(run)(w, r.WithContext(ctx))
	}))
	srv.Listener = tunnelListener{srv.Listener}
	srv.Start()
	h.addr = srv.Listener.Addr().String()
	t.Cleanup(func() { cancel(); srv.Close() })
	return h
}

// tunnelListener accepts connections without write deadlines: the stream of
// `werbot connect` has none.
type tunnelListener struct{ net.Listener }

func (l tunnelListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return tunnelConn{c}, err
}

type tunnelConn struct{ net.Conn }

func (tunnelConn) SetWriteDeadline(time.Time) error { return nil }

// requireEnded fails unless the request is over within d.
func (h *half) requireEnded(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-h.ended:
	case <-time.After(d):
		t.Fatal("the request goes on")
	}
}

// gate is the connection of a client that can stop reading it.
type gate struct {
	net.Conn
	mu   sync.Mutex    // held while the client reads nothing, but for what a read that waits already gets
	sent *bytes.Buffer // nil: not kept
}

func (g *gate) Write(p []byte) (int, error) {
	if g.sent != nil {
		g.sent.Write(p)
	}
	return g.Conn.Write(p)
}

func (g *gate) Read(p []byte) (int, error) {
	g.mu.Lock()
	g.mu.Unlock() //nolint:staticcheck // it only waits
	return g.Conn.Read(p[:min(len(p), 512)])
}

// rawClient is a client whose connection a test holds.
type rawClient struct {
	conn  *gate
	out   io.Reader            // what comes on stdout
	write func(p []byte) error // to stdin
}

// rawClients connect with stdin and stdout.
var rawClients = map[string]func(t *testing.T, h *half) *rawClient{"WebSocket": rawWebSocket, "SPDY": rawSPDY}

func (h *half) dial(t *testing.T) *gate {
	t.Helper()
	c, err := net.Dial("tcp", h.addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return &gate{Conn: c}
}

func rawWebSocket(t *testing.T, h *half) *rawClient {
	t.Helper()
	g := h.dial(t)
	cfg, err := websocket.NewConfig("ws://"+h.addr+execPath+"?stdin=1&stdout=1&command=x", "http://"+h.addr)
	require.NoError(t, err)
	cfg.Protocol = []string{"v5.channel.k8s.io"}
	ws, err := websocket.NewClient(cfg, g)
	require.NoError(t, err)
	ws.PayloadType = websocket.BinaryFrame
	return &rawClient{conn: g, out: &wsOutput{ws: ws}, write: func(p []byte) error {
		_, err := ws.Write(append([]byte{0}, p...))
		return err
	}}
}

// wsOutput is channel 1 of ws.
type wsOutput struct {
	ws   *websocket.Conn
	rest []byte
}

func (o *wsOutput) Read(p []byte) (int, error) {
	for len(o.rest) == 0 {
		var m []byte
		if err := websocket.Message.Receive(o.ws, &m); err != nil {
			return 0, err
		}
		if m[0] == 1 {
			o.rest = m[1:]
		}
	}
	n := copy(p, o.rest)
	o.rest = o.rest[n:]
	return n, nil
}

func rawSPDY(t *testing.T, h *half) *rawClient {
	t.Helper()
	g := h.dial(t)
	c := upgradeSPDY(t, g)
	streams := map[string]*spdystream.Stream{}
	for _, name := range []string{"error", "stdin", "stdout"} {
		streams[name] = openStream(t, c, name)
	}
	return &rawClient{conn: g, out: streams["stdout"], write: func(p []byte) error {
		_, err := streams["stdin"].Write(p)
		return err
	}}
}

// upgradeSPDY switches g to SPDY/3.1 for an exec with stdin and stdout. The client
// is the package under client-go, which waits for nothing on its own.
func upgradeSPDY(t *testing.T, g *gate) *spdystream.Connection {
	t.Helper()
	_, err := io.WriteString(g, "POST "+execPath+"?stdin=1&stdout=1&command=x HTTP/1.1\r\nHost: prod\r\nContent-Length: 0\r\n"+strings.Join(spdyHeaders, "\r\n")+"\r\n\r\n")
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(g), nil) //nolint:bodyclose // the connection goes on
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
	c, err := spdystream.NewConnection(g, false)
	require.NoError(t, err)
	go c.Serve(spdystream.NoOpStreamHandler)
	t.Cleanup(func() { _ = g.Close() })
	return c
}

var spdyHeaders = []string{"Connection: Upgrade", "Upgrade: SPDY/3.1", "X-Stream-Protocol-Version: v4.channel.k8s.io"}

// openStream opens a stream and waits for the answer.
func openStream(t *testing.T, c *spdystream.Connection, name string) *spdystream.Stream {
	t.Helper()
	s, err := c.CreateStream(http.Header{"streamType": {name}}, nil, false)
	require.NoError(t, err)
	require.NoError(t, s.WaitTimeout(5*time.Second))
	t.Cleanup(func() { _ = s.Reset() }) // frees what waits unread
	return s
}

// requireEcho proves that the streams of c work: the command echoes a line.
func (c *rawClient) requireEcho(t *testing.T) {
	t.Helper()
	require.NoError(t, c.write([]byte("ping\n")))
	b := make([]byte, 5)
	_, err := io.ReadFull(c.out, b)
	require.NoError(t, err)
	require.Equal(t, "ping\n", string(b))
}
