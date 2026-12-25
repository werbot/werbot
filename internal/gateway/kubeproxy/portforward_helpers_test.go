package kubeproxy_test

import (
	"bufio"
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/websocket"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	spdytransport "k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

const forwardPath = podsPath + "/web/portforward"

// tunnelProtocol is the WebSocket protocol of a port-forward: SPDY in messages.
const tunnelProtocol = "SPDY/3.1+portforward.k8s.io"

// forwardEnv is a session whose pod serves ports, with an end and a count of its
// activity.
type forwardEnv struct {
	*env
	out     outbound
	touches atomic.Int64
	ctx     context.Context
	end     context.CancelFunc // of the session
}

func newForward(t testing.TB, serve func(port string, conn io.ReadWriteCloser) error) *forwardEnv {
	t.Helper()
	noNewGoroutines(t)
	e := &forwardEnv{env: newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ForwardPath: kubetest.Forward(serve)}})}
	e.session.Dial = e.out.through(e.dials.dial)
	ctx := gateway.WithActivity(gateway.WithHooks(context.Background(), e.hooks), func() { e.touches.Add(1) })
	e.ctx, e.end = context.WithCancel(ctx)
	t.Cleanup(e.end)
	return e
}

// outbound keeps the connections to the cluster.
type outbound struct {
	open  atomic.Int64
	mu    sync.Mutex
	conns []*net.TCPConn
}

func (o *outbound) through(dial func(ctx context.Context, network, address string) (net.Conn, error)) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		o.open.Add(1)
		o.mu.Lock()
		defer o.mu.Unlock()
		o.conns = append(o.conns, c.(*net.TCPConn))
		return outConn{c, sync.OnceFunc(func() { o.open.Add(-1) })}, nil
	}
}

// eof ends what comes from the cluster.
func (o *outbound) eof() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, c := range o.conns {
		_ = c.CloseRead()
	}
}

type outConn struct {
	net.Conn
	closed func()
}

func (c outConn) Close() error {
	defer c.closed()
	return c.Conn.Close()
}

// serveFront starts the https front of the session.
func (e *forwardEnv) serveFront(t testing.TB) {
	t.Helper()
	e.start(t, func(s *http.Server) { s.BaseContext = func(net.Listener) context.Context { return e.ctx } })
}

// connectFront is the local port of werbot connect: each connection is a session of
// its own, whose stream has no deadlines.
func (e *forwardEnv) connectFront(t testing.TB) string {
	t.Helper()
	e.session.Resource = resource(t, e.cfg)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var sessions sync.WaitGroup
	sessions.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s := &gateway.Session{ID: e.session.ID, Kind: gateway.KindStream, Stream: struct{ io.ReadWriteCloser }{c}, User: e.session.User,
				Resource: e.session.Resource, Secret: e.session.Secret, Dial: e.session.Dial, Recording: e.session.Recording}
			sessions.Go(func() { _ = kubeproxy.New().Serve(e.ctx, s) })
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		e.end()
		sessions.Wait()
	})
	return ln.Addr().String()
}

// forwardFronts are the ways to a session, as a client-go config sees them.
var forwardFronts = map[string]func(e *forwardEnv, t testing.TB) target{
	"https": func(e *forwardEnv, t testing.TB) target {
		e.http2 = true
		e.serveFront(t)
		ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: e.front.Certificate().Raw})
		return target{e.front.URL, rest.Config{Proxy: noProxy, TLSClientConfig: rest.TLSClientConfig{CAData: ca}}}
	},
	"werbot connect": func(e *forwardEnv, t testing.TB) target {
		return target{"http://" + e.connectFront(t), rest.Config{Proxy: noProxy}}
	},
}

// forwardDialers are the two ways of kubectl port-forward.
var forwardDialers = map[string]func(t testing.TB, g *target, u *url.URL) httpstream.Dialer{
	"WebSocket": func(t testing.TB, g *target, u *url.URL) httpstream.Dialer {
		d, err := portforward.NewSPDYOverWebsocketDialerForStreaming(u, &g.cfg)
		require.NoError(t, err)
		return d
	},
	"SPDY": func(t testing.TB, g *target, u *url.URL) httpstream.Dialer {
		rt, up, err := spdytransport.RoundTripperFor(&g.cfg)
		require.NoError(t, err)
		return spdytransport.NewDialerForStreaming(up, &http.Client{Transport: rt}, http.MethodPost, u)
	},
}

// eachForward runs f over both ways to a session with both of kubectl.
func eachForward(t *testing.T, f func(t *testing.T, front func(*forwardEnv, testing.TB) target, protocol string)) {
	t.Helper()
	for name, front := range forwardFronts {
		for protocol := range forwardDialers {
			t.Run(name+", "+protocol, func(t *testing.T) { f(t, front, protocol) })
		}
	}
}

// forward runs kubectl port-forward to ports; the result has the local address of
// each. stop ends it.
func (g target) forward(t testing.TB, protocol string, ports ...string) (addrs map[string]string, stop func()) {
	t.Helper()
	u, err := url.Parse(g.url + forwardPath)
	require.NoError(t, err)
	specs := make([]string, len(ports))
	for i, p := range ports {
		specs[i] = "0:" + p
	}
	stopped, ready, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	pf, err := portforward.NewOnAddressesForStreaming(forwardDialers[protocol](t, &g, u), []string{"127.0.0.1"}, specs, stopped, ready, io.Discard, io.Discard)
	require.NoError(t, err)
	go func() { done <- pf.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal("the port-forward did not start: ", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the port-forward does not start")
	}
	got, err := pf.GetPorts()
	require.NoError(t, err)
	addrs = map[string]string{}
	for _, p := range got {
		addrs[strconv.Itoa(int(p.Remote))] = net.JoinHostPort("127.0.0.1", strconv.Itoa(int(p.Local)))
	}
	stop = sync.OnceFunc(func() {
		close(stopped)
		require.NoError(t, <-done)
	})
	t.Cleanup(stop)
	return addrs, stop
}

// tunnel is a port-forward whose connection a test holds.
type tunnel struct {
	conn *heldConn
	sc   httpstream.Connection
	n    int // connections opened
}

// heldConn is a connection whose client reads nothing while mu is held.
type heldConn struct {
	net.Conn
	mu   sync.Mutex
	read atomic.Int64
}

func (c *heldConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	c.mu.Unlock() //nolint:staticcheck // it waits, and does not hold mu while it reads
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// openTunnel upgrades a connection to addr; it pings every ping (0: never).
func openTunnel(t *testing.T, addr, protocol string, ping time.Duration) *tunnel {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	g := &heldConn{Conn: c}
	tn, inner := &tunnel{conn: g}, net.Conn(g)
	if protocol == "WebSocket" {
		cfg, err := websocket.NewConfig("ws://"+addr+forwardPath, "http://"+addr)
		require.NoError(t, err)
		cfg.Protocol = []string{tunnelProtocol}
		ws, err := websocket.NewClient(cfg, g)
		require.NoError(t, err)
		ws.PayloadType = websocket.BinaryFrame
		inner = ws
	} else {
		_, err := io.WriteString(g, "POST "+forwardPath+" HTTP/1.1\r\nHost: prod\r\nContent-Length: 0\r\n"+strings.Join(forwardSPDY, "\r\n")+"\r\n\r\n")
		require.NoError(t, err)
		res, err := http.ReadResponse(bufio.NewReader(g), nil) //nolint:bodyclose // the connection goes on
		require.NoError(t, err)
		require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
	}
	tn.sc, err = spdy.NewClientConnectionWithPings(inner, ping)
	require.NoError(t, err)
	t.Cleanup(func() { _ = g.Close(); _ = tn.sc.Close() })
	return tn
}

var forwardSPDY = []string{"Connection: Upgrade", "Upgrade: SPDY/3.1", "X-Stream-Protocol-Version: portforward.k8s.io"}

// port opens a connection to a port of the pod.
func (tn *tunnel) port(t *testing.T, port string) httpstream.Stream {
	t.Helper()
	tn.n++
	open := func(kind string) httpstream.Stream {
		s, err := tn.sc.CreateStream(http.Header{"streamType": {kind}, "port": {port}, "requestID": {strconv.Itoa(tn.n)}})
		require.NoError(t, err)
		return s
	}
	open("error")
	s := open("data")
	t.Cleanup(func() { _ = tn.conn.Close(); _ = s.Reset() }) // the reset would wait for a full connection
	return s
}

// requireEcho sends a line to an echoing port and reads it back.
func requireEcho(t *testing.T, conn io.ReadWriter) {
	t.Helper()
	_, err := io.WriteString(conn, "ping\n")
	require.NoError(t, err)
	b := make([]byte, 5)
	_, err = io.ReadFull(conn, b)
	require.NoError(t, err)
	require.Equal(t, "ping\n", string(b))
}

// refused asks for an upgrade that must not come and returns the answer.
func (e *forwardEnv) refused(t testing.TB, method, target, body string, headers ...string) answer {
	t.Helper()
	res := e.open(t, method, target, body, headers...)
	if res.StatusCode == http.StatusSwitchingProtocols {
		_ = res.Body.Close()
		t.Fatal("the upgrade is served")
	}
	return read(t, res)
}

// waitLines waits for n lines, for d at most.
func (e *forwardEnv) waitLines(t testing.TB, n int, d time.Duration) []string {
	t.Helper()
	require.Eventually(t, func() bool { return len(e.sink.kept()) >= n }, d, time.Millisecond, "the port-forward goes on")
	return e.sink.kept()
}
