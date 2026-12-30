package gateway

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/httpsfront"
	"github.com/werbot/werbot/internal/gateway/httpsfront/fronttest"
)

// serveWith is an http session whose requests h serves, behind frontServer.
func (e *httpEnv) serveWith(t *testing.T, proto int, conns *atomic.Int32, h http.HandlerFunc) (srv *httptest.Server, s *Session, end context.CancelCauseFunc, done <-chan error) {
	t.Helper()
	s, end, done = e.sessionWith(t, h)
	return frontServer(t, proto, conns, s.HTTP.Handler), s, end, done
}

// sessionWith is a running http session whose requests h serves.
func (e *httpEnv) sessionWith(t *testing.T, h http.HandlerFunc) (s *Session, end context.CancelCauseFunc, done <-chan error) {
	t.Helper()
	swapConnector(t, handlerConn{h: h})
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	end, done = e.run(t, s)
	return s, end, done
}

// frontServer speaks HTTP/1.1 or HTTP/2 as the https front does and counts its
// connections, whose socket buffers do not grow.
func frontServer(t *testing.T, proto int, conns *atomic.Int32, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = proto == 2
	srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		conns.Add(1)
		_ = c.(*tls.Conn).NetConn().(*net.TCPConn).SetWriteBuffer(fronttest.SocketBuffer)
		return httpsfront.WithConn(ctx, c)
	}
	srv.StartTLS()
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv
}

// handlerConn is webapp with h as its handler.
type handlerConn struct {
	webConn
	h http.Handler
}

func (c handlerConn) Handler(context.Context, *Session) (http.Handler, error) { return c.h, nil }

func getRoot(t *testing.T, srv *httptest.Server) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/", nil)
	require.NoError(t, err)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	return res
}

// A handler that answers when its session ends still reaches the client, and the
// connection serves the next request, also after the time an answer has.
func TestHTTPEndKeepsAnswer(t *testing.T) {
	for _, proto := range []int{1, 2} {
		e := newHTTPEnv(t)
		started := make(chan struct{})
		var conns atomic.Int32
		srv, _, end, done := e.serveWith(t, proto, &conns, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			http.Error(w, "the session ended", http.StatusBadGateway)
		})
		go func() { <-started; end(nil) }()
		res := getRoot(t, srv)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		assert.Equal(t, http.StatusBadGateway, res.StatusCode, "HTTP/%d", proto)
		assert.Equal(t, "the session ended\n", string(body))
		<-done
		time.Sleep(answerGrace + 100*time.Millisecond)
		res = getRoot(t, srv)
		assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode, "HTTP/%d: the ended session", proto)
		require.NoError(t, res.Body.Close())
		assert.Equal(t, int32(1), conns.Load(), "HTTP/%d: the connection goes on", proto)
	}
}

// An open request counts as activity by what it brings: each write restarts the
// idle timeout, and one that brings nothing does not hold its session.
func TestHTTPOpenRequestIdles(t *testing.T) {
	e := newHTTPEnv(t)
	events := make(chan struct{})
	srv, s, _, done := e.serveWith(t, 1, new(atomic.Int32), func(w http.ResponseWriter, r *http.Request) {
		for {
			_ = http.NewResponseController(w).Flush()
			select {
			case <-events:
				_, _ = io.WriteString(w, "event\n")
			case <-r.Context().Done():
				return
			}
		}
	})
	res := getRoot(t, srv)
	defer res.Body.Close() //nolint:errcheck // ended by the sweeper
	c := e.p.active.countersOf(s.ID)
	expireAt := func(mark int64) { e.p.active.expire(c.started.Add(time.Duration(mark) + HTTPIdleTimeout)) }
	opened := c.last.Load()
	events <- struct{}{}
	_, err := io.ReadFull(res.Body, make([]byte, len("event\n")))
	require.NoError(t, err)
	event := c.last.Load()
	require.Greater(t, event, opened)
	expireAt(opened)
	events <- struct{}{} // the request goes on
	_, err = io.ReadFull(res.Body, make([]byte, len("event\n")))
	require.NoError(t, err, "a watch that works is not idle")
	expireAt(c.last.Load())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a watch without events holds its session")
	}
	assert.Equal(t, []string{"idle_timeout"}, e.waitEnds(t, s.ID))
}
