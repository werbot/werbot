package gateway

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/httpsfront/fronttest"
)

func write(w http.ResponseWriter) error {
	_, err := w.Write(make([]byte, 64<<10))
	return err
}

func flush(w http.ResponseWriter) error {
	_, _ = w.Write(make([]byte, 2<<10)) // stays in the buffer of net/http
	return http.NewResponseController(w).Flush()
}

// untilFails counts the calls of write in n and closes returned after the last.
func untilFails(write func(http.ResponseWriter) error, n *atomic.Int64, returned chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		defer close(returned)
		for write(w) == nil {
			n.Add(1)
		}
	}
}

// waitStill waits until n has moved and then stands still: the writes wait.
func waitStill(t *testing.T, n *atomic.Int64) {
	t.Helper()
	last, since := int64(0), time.Now()
	require.Eventually(t, func() bool {
		if now := n.Load(); now != last {
			last, since = now, time.Now()
		}
		return last > 0 && time.Since(since) > time.Second
	}, 30*time.Second, 20*time.Millisecond)
}

// requireReturns checks that a request returned before its session was over, and
// that both took less than d since ended.
func requireReturns(t *testing.T, returned chan struct{}, done <-chan error, ended time.Time, d time.Duration) {
	t.Helper()
	<-done
	assert.Less(t, time.Since(ended), d)
	select {
	case <-returned:
	default:
		t.Error("the session ended before its request")
	}
}

// clientTLS trusts srv.
func clientTLS(srv *httptest.Server) *tls.Config {
	cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.ServerName = "example.com" // in the certificate of httptest
	return cfg
}

// getUnread is a GET over a new HTTP/2 connection that is not read.
func getUnread(t *testing.T, srv *httptest.Server) *fronttest.Client {
	t.Helper()
	c := fronttest.Dial(t, srv.Listener.Addr().String(), clientTLS(srv))
	c.Get(t, srv.URL+"/")
	return c
}

// A request whose client reads nothing ends with its session, before the pipeline
// gives up waiting for it, so the handler can finish its log: over HTTP/1.1, over
// an HTTP/2 stream that is not read and over an HTTP/2 connection that is not.
func TestHTTPEndFreesBlockedWrite(t *testing.T) {
	unreadBody := func(t *testing.T, srv *httptest.Server) { getRoot(t, srv) } //nolint:bodyclose // not read on purpose
	unreadConn := func(t *testing.T, srv *httptest.Server) { getUnread(t, srv) }
	for name, tc := range map[string]struct {
		proto int
		get   func(t *testing.T, srv *httptest.Server)
		write func(w http.ResponseWriter) error
	}{
		"HTTP/1.1":                 {1, unreadBody, write},
		"HTTP/2 stream":            {2, unreadBody, write},
		"HTTP/2 connection":        {2, unreadConn, write},
		"HTTP/2 connection, flush": {2, unreadConn, flush},
	} {
		t.Run(name, func(t *testing.T) {
			e, returned := newHTTPEnv(t), make(chan struct{})
			var n atomic.Int64
			srv, _, end, done := e.serveWith(t, tc.proto, new(atomic.Int32), untilFails(tc.write, &n, returned))
			tc.get(t, srv)
			waitStill(t, &n)
			end(nil)
			requireReturns(t, returned, done, time.Now(), 3*answerGrace)
		})
	}
}

// An informational answer waits for an HTTP/2 connection too.
func TestHTTPEndFreesInformational(t *testing.T) {
	e, returned := newHTTPEnv(t), make(chan struct{})
	var n atomic.Int64
	srv, _, end, done := e.serveWith(t, 2, new(atomic.Int32), func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		w.Header().Set("Link", strings.Repeat("<x>,", 4<<10))
		for r.Context().Err() == nil {
			w.WriteHeader(http.StatusEarlyHints)
			n.Add(1)
		}
	})
	getUnread(t, srv)
	waitStill(t, &n)
	end(nil)
	requireReturns(t, returned, done, time.Now(), 3*answerGrace)
}

// An upgraded connection ends with its session too, also when the goodbye of TLS
// waits for a client that reads nothing.
func TestHTTPEndFreesUpgraded(t *testing.T) {
	e, returned := newHTTPEnv(t), make(chan struct{})
	var n atomic.Int64
	srv, _, end, done := e.serveWith(t, 1, new(atomic.Int32), func(w http.ResponseWriter, _ *http.Request) {
		defer close(returned)
		c, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
		for err == nil {
			_, err = c.Write(make([]byte, 64<<10))
			n.Add(1)
		}
		// The goodbye has a deadline of its own and may still fit into a buffer: a
		// write without a deadline that fills the buffers stands for it.
		raw := c.(*tls.Conn).NetConn()
		_ = raw.SetWriteDeadline(time.Time{})
		for err = nil; err == nil; {
			_, err = raw.Write(make([]byte, 64<<10))
		}
	})
	res := getRoot(t, srv)
	defer res.Body.Close() //nolint:errcheck // closed by the server
	waitStill(t, &n)
	end(nil)
	requireReturns(t, returned, done, time.Now(), 3*answerGrace)
}

// A client that says it is done and reads nothing more ends its request while the
// session goes on.
func TestHTTPClientLeavesBlockedWrite(t *testing.T) {
	e, returned := newHTTPEnv(t), make(chan struct{})
	var n atomic.Int64
	srv, s, _, done := e.serveWith(t, 1, new(atomic.Int32), untilFails(write, &n, returned))
	c, err := tls.Dial("tcp", srv.Listener.Addr().String(), clientTLS(srv)) //nolint:noctx // loopback
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	_, err = io.WriteString(c, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	require.NoError(t, err)
	waitStill(t, &n)
	require.NoError(t, c.CloseWrite())
	select {
	case <-returned:
	case <-time.After(3 * answerGrace):
		t.Fatal("the request of a client that left goes on")
	}
	select {
	case <-done:
		t.Fatal("the session ended with one of its clients")
	default:
	}
	assert.Contains(t, e.p.active.ids(), s.ID)
}

// slowDeadline is a writer whose deadline takes until proceed closes to set.
type slowDeadline struct {
	*httptest.ResponseRecorder
	proceed chan struct{}
}

func (w slowDeadline) SetWriteDeadline(time.Time) error { <-w.proceed; return nil }

// The deadline of a request that ended is not set later than release: the
// connection may serve the next request then.
func TestBoundReleaseWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := slowDeadline{httptest.NewRecorder(), make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		release := (&meteredWriter{ResponseWriter: w, m: meter{ctx: ctx}}).bound(ctx, &meteredBody{})
		cancel()
		synctest.Wait()
		released := make(chan struct{})
		go func() { release(); close(released) }()
		synctest.Wait()
		select {
		case <-released:
			t.Error("released while the deadline is being set")
		default:
		}
		close(w.proceed)
		<-released
	})
}
