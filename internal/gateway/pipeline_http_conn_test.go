package gateway

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/httpsfront/fronttest"
)

// twoSessions serves the paths below /ending/ in one session and the others in
// another: a front with both on one connection.
func twoSessions(ending, staying *Session) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/ending/") {
			ending.HTTP.Handler.ServeHTTP(w, r)
			return
		}
		staying.HTTP.Handler.ServeHTTP(w, r)
	})
}

// The end of one session leaves the HTTP/2 connection to the streams of another:
// after a handler that answers, one that is busy with something else than its
// client, and one whose stream is not read.
func TestHTTPEndKeepsConnection(t *testing.T) {
	e := newHTTPEnv(t)
	busy, returned, events := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var n atomic.Int64
	ending, end, done := e.sessionWith(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ending/unread":
			untilFails(write, &n, returned)(w, r)
		case "/ending/busy":
			_, _ = io.WriteString(w, "a write that is over")
			_ = http.NewResponseController(w).Flush()
			<-busy
		default:
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}
	})
	staying, _, _ := e.sessionWith(t, func(w http.ResponseWriter, _ *http.Request) {
		for range events {
			_, _ = io.WriteString(w, "event\n")
			_ = http.NewResponseController(w).Flush()
		}
	})
	var conns atomic.Int32
	srv := frontServer(t, 2, &conns, twoSessions(ending, staying))
	open := func(path string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
		require.NoError(t, err)
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		return res
	}
	event := func(body io.Reader) {
		t.Helper()
		_, err := io.ReadFull(body, make([]byte, len("event\n")))
		require.NoError(t, err)
	}
	go func() { events <- struct{}{} }()
	watch := open("/watch")
	defer watch.Body.Close() //nolint:errcheck // test client
	event(watch.Body)
	for _, path := range []string{"/ending/answers", "/ending/busy", "/ending/unread"} {
		defer open(path).Body.Close() //nolint:errcheck // test client
	}
	waitStill(t, &n)

	end(nil)
	<-returned
	time.Sleep(3*answerGrace + 100*time.Millisecond) // nothing may happen for longer than a hanging write has
	events <- struct{}{}
	event(watch.Body)
	close(busy)
	<-done
	events <- struct{}{}
	event(watch.Body)
	close(events)
	assert.Equal(t, int32(1), conns.Load())
}

// A client whose connection pauses while its session runs is not cut: the rest
// comes once it reads again.
func TestHTTPPauseKeepsConnection(t *testing.T) {
	const chunks = 64
	e := newHTTPEnv(t)
	var n atomic.Int64
	srv, _, _, _ := e.serveWith(t, 2, new(atomic.Int32), func(w http.ResponseWriter, _ *http.Request) {
		for range chunks {
			if write(w) != nil {
				return
			}
			n.Add(1)
		}
	})
	c := getUnread(t, srv)
	waitStill(t, &n)
	require.Less(t, n.Load(), int64(chunks), "positive control: the handler waits")
	time.Sleep(3 * answerGrace) // longer than a hanging write has after the end
	assert.Equal(t, chunks*64<<10, c.ReadBody(t))
}

// A handler that writes only later than a hanging write has does not hang either:
// here on a connection another session filled.
func TestHTTPEndFreesLateWrite(t *testing.T) {
	e := newHTTPEnv(t)
	started, late, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var n atomic.Int64
	ending, end, done := e.sessionWith(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-late
		untilFails(write, new(atomic.Int64), returned)(w, r)
	})
	filling, _, _ := e.sessionWith(t, untilFails(write, &n, make(chan struct{})))
	srv := frontServer(t, 2, new(atomic.Int32), twoSessions(ending, filling))
	c := fronttest.Dial(t, srv.Listener.Addr().String(), clientTLS(srv))
	c.Get(t, srv.URL+"/ending/")
	<-started
	c.Get(t, srv.URL+"/")
	waitStill(t, &n)
	end(nil)
	ended := time.Now()
	time.Sleep(2*answerGrace + answerGrace/2) // the first look at the writes is over
	close(late)
	requireReturns(t, returned, done, ended, 4*answerGrace)
}
