package supportaccess

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// accessRig is a gate in front of handler with an access that ends when the test says so.
type accessRig struct {
	handler http.HandlerFunc
	left    time.Duration
	err     error
	looks   int
}

// ask sends a request of p for a page and returns the answer, and what the server
// panicked with.
func (a *accessRig) ask(p principal.Principal, body io.Reader) (res *httptest.ResponseRecorder, aborted any) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handler)
	left := func(context.Context, principal.Principal) (time.Duration, error) { a.looks++; return a.left, a.err }
	res = httptest.NewRecorder()
	res.Header().Set("Access-Control-Allow-Origin", "https://werbot.example.test")
	defer func() { aborted = recover() }()
	Gate(mux, nil, nil, left, nil, slog.New(slog.DiscardHandler)).ServeHTTP(res,
		httptest.NewRequestWithContext(principal.With(context.Background(), p), http.MethodPost, "/", body))
	return res, nil
}

// lateBody is a body that comes when wait returns.
type lateBody struct {
	io.Reader
	wait func()
}

func (b lateBody) Read(p []byte) (int, error) { b.wait(); return b.Reader.Read(p) }

// TestSupportAccessEndsRequest: a request of support that is open when the access ends
// reaches no handler with its body and gets no answer; one that is being answered is
// cut. While the access lasts everything arrives, and a short request needs no look.
func TestSupportAccessEndsRequest(t *testing.T) {
	staff, admin := people()
	page := strings.Repeat("x", 3*writeSize)
	send := func(w http.ResponseWriter, b string) { _, _ = io.WriteString(w, b) }
	for _, c := range []struct {
		name          string
		body, answer  bool // the access ends before the body, before the answer
		middle, flush bool // in the middle of the answer; the handler flushes first
		err           error
		status        int
		sent          int
	}{
		{name: "it lasts", status: http.StatusOK, sent: len(page) + 1},
		{name: "before the body", body: true, status: http.StatusUnauthorized},
		{name: "before the answer", answer: true, status: http.StatusUnauthorized},
		{name: "before the flush", answer: true, flush: true, status: http.StatusUnauthorized},
		{name: "in the middle", middle: true, status: http.StatusOK, sent: 1},
		{name: "it cannot be read", answer: true, err: errors.New("database"), status: http.StatusServiceUnavailable},
	} {
		synctest.Test(t, func(t *testing.T) {
			a, got := &accessRig{left: time.Hour}, ""
			end := func(now bool) {
				time.Sleep(accessCheck)
				if now {
					a.left, a.err = 0, c.err
				}
			}
			a.handler = func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if got = string(b); err != nil {
					http.Error(w, "customer data", http.StatusBadRequest)
					return
				}
				end(c.answer)
				w.Header().Set("Content-Disposition", "attachment")
				if c.flush {
					w.(http.Flusher).Flush()
				}
				send(w, "x")
				end(c.middle)
				send(w, page)
			}
			res, aborted := a.ask(staff, lateBody{strings.NewReader("body"), func() { end(c.body) }})
			assert.Equal(t, c.status, res.Code, c.name)
			assert.Equal(t, !c.body, got == "body", c.name)
			assert.Equal(t, "https://werbot.example.test", res.Header().Get("Access-Control-Allow-Origin"), c.name)
			if c.status == http.StatusOK {
				assert.Equal(t, c.sent, res.Body.Len(), c.name)
				assert.Equal(t, c.middle, aborted == http.ErrAbortHandler, c.name)
				return
			}
			assert.Equal(t, map[error]string{nil: "unauthenticated\n"}[c.err]+map[bool]string{true: "unavailable\n"}[c.err != nil], res.Body.String(), c.name)
			assert.Empty(t, res.Header().Get("Content-Disposition"), c.name)
			assert.Nil(t, aborted, c.name)

			res, _ = a.ask(admin, lateBody{strings.NewReader("body"), func() { end(c.body) }})
			assert.Equal(t, len(page)+1, res.Body.Len(), "control: %s", c.name)
		})
	}
}

// slowClient takes each part of an answer after wait.
type slowClient struct {
	http.ResponseWriter
	wait func()
}

func (s slowClient) Write(b []byte) (int, error) {
	s.wait()
	return s.ResponseWriter.Write(b)
}

// TestSupportAnswerInParts: also an answer that a handler writes at once is cut when the
// client takes it slowly.
func TestSupportAnswerInParts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		left, res := time.Hour, httptest.NewRecorder()
		parts := 0
		client := slowClient{res, func() {
			time.Sleep(accessCheck)
			if parts++; parts == 2 {
				left = 0
			}
		}}
		e := &exchange{ResponseWriter: client, last: time.Now(), left: func() (time.Duration, error) { return left, nil }}
		n, err := e.Write(make([]byte, 160<<10))
		assert.ErrorIs(t, err, errEnded)
		assert.Equal(t, []int{64 << 10, 64 << 10}, []int{n, res.Body.Len()}, "two parts of 32 KiB")
	})
}

// TestSupportBodyBesideAnswer: the body may be read while the answer is written. The
// race detector looks at it.
func TestSupportBodyBesideAnswer(t *testing.T) {
	e := &exchange{ResponseWriter: httptest.NewRecorder(), last: time.Now(), left: func() (time.Duration, error) { return time.Hour, nil }}
	const parts = 50
	var body sync.WaitGroup
	body.Go(func() {
		b := watchedBody{io.NopCloser(strings.NewReader(strings.Repeat("x", parts))), e}
		for range parts {
			_, err := b.Read(make([]byte, 1))
			assert.NoError(t, err)
			time.Sleep(accessCheck / parts * 2)
		}
	})
	for range parts {
		_, err := e.Write([]byte("x"))
		assert.NoError(t, err)
		time.Sleep(accessCheck / parts * 2)
	}
	body.Wait()
}

// TestSupportClientGone: a client that leaves a slow request is no error in the log. An
// access that cannot be read is one.
func TestSupportClientGone(t *testing.T) {
	staff, _ := people()
	for _, gone := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx, leave := context.WithCancel(principal.With(t.Context(), staff))
			defer leave()
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(accessCheck)
				if gone {
					leave()
				}
				_, _ = io.WriteString(w, "x")
			})
			left := func(ctx context.Context, _ principal.Principal) (time.Duration, error) {
				return 0, cmp.Or(ctx.Err(), errors.New("database"))
			}
			var log strings.Builder
			Gate(mux, nil, nil, left, nil, slog.New(slog.NewTextHandler(&log, nil))).ServeHTTP(httptest.NewRecorder(),
				httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
			assert.Equal(t, !gone, strings.Contains(log.String(), "level=ERROR"), log.String())
		})
	}
}

// TestSupportWebSocketAfterEnd: when the access ends, or cannot be read, before a slow
// handler takes the connection, no stream opens and the client reads why.
func TestSupportWebSocketAfterEnd(t *testing.T) {
	staff, admin := people()
	for _, c := range []struct {
		name   string
		p      principal.Principal
		left   time.Duration
		err    error
		status int
	}{
		{"it lasts", staff, time.Hour, nil, http.StatusSwitchingProtocols},
		{"it has ended", staff, 0, nil, http.StatusUnauthorized},
		{"it cannot be read", staff, 0, errors.New("database"), http.StatusServiceUnavailable},
		{"a member", admin, 0, nil, http.StatusSwitchingProtocols},
	} {
		opened := make(chan bool, 1)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/terminal", func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(2 * accessCheck)
			conn, err := websocket.Accept(w, r, nil)
			if opened <- err == nil; err == nil {
				_ = conn.Write(r.Context(), websocket.MessageText, []byte("hello"))
				_ = conn.CloseNow()
			}
		})
		left := func(context.Context, principal.Principal) (time.Duration, error) { return c.left, c.err }
		gate := Gate(mux, nil, nil, left, nil, slog.New(slog.DiscardHandler))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gate.ServeHTTP(w, r.WithContext(principal.With(r.Context(), c.p)))
		}))
		conn, res, err := websocket.Dial(t.Context(), srv.URL+"/api/terminal", nil) //nolint:bodyclose // websocket.Dial owns the body
		require.NotNil(t, res, "%s: %v", c.name, err)
		assert.Equal(t, c.status, res.StatusCode, c.name)
		assert.Equal(t, c.status == http.StatusSwitchingProtocols, <-opened, c.name)
		if err == nil {
			_, b, err := conn.Read(t.Context())
			assert.NoError(t, err, c.name)
			assert.Equal(t, "hello", string(b), c.name)
			_ = conn.CloseNow()
		}
		srv.Close()
	}
}

// TestSupportUpgradeOnce: the look before the connection is taken decides. A second one
// for the 101 could refuse a stream that opens.
func TestSupportUpgradeOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		left, res := time.Hour, httptest.NewRecorder()
		e := &exchange{ResponseWriter: res, last: time.Now(), left: func() (time.Duration, error) { return left, nil }}
		time.Sleep(accessCheck)
		require.NotNil(t, e.Unwrap())
		left = 0
		time.Sleep(accessCheck)
		e.WriteHeader(http.StatusSwitchingProtocols)
		assert.Equal(t, http.StatusSwitchingProtocols, res.Code)
		assert.Nil(t, e.Unwrap())
	})
}

// TestSupportShortRequest: a short request is not looked at again, and a regular member
// not at all: their handler has the connection itself, however long it takes.
func TestSupportShortRequest(t *testing.T) {
	staff, admin := people()
	synctest.Test(t, func(t *testing.T) {
		var got http.ResponseWriter
		a := &accessRig{left: time.Hour, handler: func(w http.ResponseWriter, _ *http.Request) { got = w; _, _ = io.WriteString(w, "x") }}
		res, _ := a.ask(staff, strings.NewReader("body"))
		assert.Equal(t, "x", res.Body.String())
		assert.Zero(t, a.looks)
		res, _ = a.ask(admin, lateBody{strings.NewReader("body"), func() { time.Sleep(time.Minute) }})
		assert.Same(t, res, got)
		assert.Zero(t, a.looks)
	})
}
