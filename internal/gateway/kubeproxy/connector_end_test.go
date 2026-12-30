package kubeproxy_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// The end of the session ends Serve of both kinds, a running watch included.
func TestConnectorEndsWithSession(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	e.session.Resource = resource(t, e.cfg)
	ctx, cancel := context.WithCancel(t.Context())
	client, conn := net.Pipe()
	defer client.Close() //nolint:errcheck // test pipe
	httpSession := &gateway.Session{Kind: gateway.KindHTTP}
	e.session.Kind, e.session.Stream = gateway.KindStream, conn
	streamed, waited := make(chan error, 1), make(chan error, 1)
	go func() { streamed <- kubeproxy.New().Serve(ctx, e.session) }()
	go func() { waited <- kubeproxy.New().Serve(ctx, httpSession) }()
	e.openWatch(t, client)
	select {
	case <-waited:
		t.Fatal("Serve of an http session ended before the session")
	default:
	}
	cancel()
	require.NoError(t, wait(t, streamed, time.Second))
	require.NoError(t, wait(t, waited, time.Second))
	require.Eventually(t, func() bool { return e.api.Open() == 0 }, 5*time.Second, time.Millisecond)
}

// openWatch starts a watch over conn and reads its first event.
func (e *env) openWatch(t *testing.T, conn net.Conn) *bufio.Reader {
	t.Helper()
	_, err := io.WriteString(conn, "GET "+podsPath+"?watch=1 HTTP/1.1\r\nHost: prod\r\n\r\n")
	require.NoError(t, err)
	r := bufio.NewReader(conn)
	res, err := http.ReadResponse(r, nil) //nolint:bodyclose // the connection is closed
	require.NoError(t, err)
	body := bufio.NewReader(res.Body)
	e.passEvent(t, body)
	return body
}

// passEvent passes one event through the running watch.
func (e *env) passEvent(t *testing.T, body *bufio.Reader) {
	t.Helper()
	e.api.Send(t, []byte(event))
	line, err := body.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, event, line)
}

// A client that leaves an open watch ends its stream session and the watch at
// the API server.
func TestClientLeavesStream(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	e.session.Resource = resource(t, e.cfg)
	client, served := e.stream(t)
	e.openWatch(t, client)
	require.Equal(t, 1, e.api.Open())
	require.NoError(t, client.Close())
	require.NoError(t, wait(t, served, 5*time.Second))
	require.Eventually(t, func() bool { return e.api.Open() == 0 }, 5*time.Second, time.Millisecond)
}

// countWriter counts the writes of an answer, as the pipeline does to tell that
// a session is active.
type countWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (w countWriter) Write(p []byte) (int, error) { w.n.Add(1); return w.ResponseWriter.Write(p) }
func (w countWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Each event of a watch is a write of the answer the pipeline sees, so a watch
// that works keeps its session; once the client left, nothing is written.
func TestWatchIsActivity(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	e.session.Resource = resource(t, e.cfg)
	h, err := kubeproxy.New().Handler(t.Context(), e.session)
	require.NoError(t, err)
	defer h.(io.Closer).Close() //nolint:errcheck // the journal is not read
	var writes atomic.Int64
	ended := make(chan struct{})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		h.ServeHTTP(countWriter{w, &writes}, r)
	}))
	defer front.Close()
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close() //nolint:errcheck // closed below
	require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	body := e.openWatch(t, conn)
	for range 3 {
		before := writes.Load()
		e.passEvent(t, body)
		require.Greater(t, writes.Load(), before)
	}
	require.NoError(t, conn.Close())
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the request of a client that left goes on")
	}
}
