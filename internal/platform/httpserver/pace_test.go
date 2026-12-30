package httpserver_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

const (
	limit = 400 * time.Millisecond
	beat  = limit / 4 // of a client that is slow but goes on
)

var limits = httpserver.Limits{Body: limit, Gap: limit, Answer: limit,
	Steady: func(r *http.Request) bool { return r.URL.Path == "/steady" }}

// overBoth is serveBoth with a server that paces h.
func overBoth(t *testing.T, h http.HandlerFunc, f func(t *testing.T, url string, hc *http.Client)) {
	t.Helper()
	serveBoth(t, httpserver.Pace(h, limits), f)
}

// start serves h as New does, with limit for a connection that takes no byte.
func start(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = httpserver.New("", h)
	require.NotNil(t, srv.Config.HTTP2)
	srv.Config.HTTP2.WriteByteTimeout = limit
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// serveBoth runs f with a server of h and a client of its own, over HTTP/1.1 and HTTP/2,
// which take little ahead of their reader.
func serveBoth(t *testing.T, h http.Handler, f func(t *testing.T, url string, hc *http.Client)) {
	t.Helper()
	for _, name := range []string{"HTTP/1.1", "HTTP/2"} {
		t.Run(name, func(t *testing.T) {
			srv := start(t, h)
			p := new(http.Protocols)
			p.SetHTTP1(name == "HTTP/1.1")
			p.SetUnencryptedHTTP2(name == "HTTP/2")
			tr := &http.Transport{Protocols: p, HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10}}
			dialer := &net.Dialer{}
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := dialer.DialContext(ctx, network, addr)
				if err == nil {
					err = c.(*net.TCPConn).SetReadBuffer(32 << 10)
				}
				return c, err
			}
			t.Cleanup(tr.CloseIdleConnections)
			f(t, srv.URL, &http.Client{Transport: tr})
		})
	}
}

// parts is a body that sends one part after each pause.
func parts(ps []string, pause time.Duration) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		for _, p := range ps {
			time.Sleep(pause)
			if _, err := io.WriteString(pw, p); err != nil {
				return
			}
		}
		_ = pw.Close()
	}()
	return pr
}

func post(t *testing.T, hc *http.Client, url string, body io.Reader) (status int, answer string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, body)
	require.NoError(t, err)
	res, err := hc.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(b)
}

// TestPaceBody: a body has a limit in total, a steady one only for the gaps in it. A
// handler that calls the missing body a bad request answers 408, other answers stay.
func TestPaceBody(t *testing.T) {
	eight := strings.Split("12345678", "") // twice the limit in all
	overBoth(t, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		switch {
		case err == nil:
			_, _ = w.Write(b)
		case !errors.Is(err, os.ErrDeadlineExceeded):
			http.Error(w, err.Error(), http.StatusTeapot)
		case r.URL.Query().Has("denied"):
			http.Error(w, "denied", http.StatusUnauthorized)
		default:
			http.Error(w, "unreadable", http.StatusBadRequest)
		}
	}, func(t *testing.T, url string, hc *http.Client) {
		for _, c := range []struct {
			name, path string
			parts      []string
			pause      time.Duration
			status     int
			answer     string
		}{
			{"in time", "/", eight[:2], beat, http.StatusOK, "12"},
			{"too slow", "/", eight, beat, http.StatusRequestTimeout, "unreadable\n"},
			{"too slow, another answer", "/?denied", eight, beat, http.StatusUnauthorized, "denied\n"},
			{"steady", "/steady", eight, beat, http.StatusOK, "12345678"},
			{"steady, then a gap", "/steady", eight[:2], 2 * limit, http.StatusRequestTimeout, "unreadable\n"},
		} {
			begin := time.Now()
			status, answer := post(t, hc, url+c.path, parts(c.parts, c.pause))
			assert.Equal(t, c.status, status, c.name)
			assert.Equal(t, c.answer, answer, c.name)
			if c.status != http.StatusOK {
				assert.Less(t, time.Since(begin), 2*limit, c.name)
			}
		}
	})
}

// TestPaceBadRequest: only a body that is too late turns 400 into 408.
func TestPaceBadRequest(t *testing.T) {
	overBoth(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		http.Error(w, "no", http.StatusBadRequest)
	}, func(t *testing.T, url string, hc *http.Client) {
		status, _ := post(t, hc, url, strings.NewReader("x"))
		assert.Equal(t, http.StatusBadRequest, status)
	})
}

// TestPaceLongCall: the limits end with the body and between the parts of the answer. A
// handler that works longer keeps its context and its stream.
func TestPaceLongCall(t *testing.T) {
	overBoth(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		for range 3 {
			time.Sleep(3 * limit / 2)
			if r.Context().Err() != nil {
				return
			}
			_, _ = io.WriteString(w, "x")
			w.(http.Flusher).Flush()
		}
	}, func(t *testing.T, url string, hc *http.Client) {
		for path, body := range map[string]io.Reader{"/": strings.NewReader("body"), "/empty": nil, "/steady": strings.NewReader("body")} { // on one connection
			status, answer := post(t, hc, url+path, body)
			assert.Equal(t, http.StatusOK, status, path)
			assert.Equal(t, "xxx", answer, path)
		}
	})
}

// TestPaceAnswer: a client that takes nothing for the limit loses its handler. One that
// takes a little again and again gets all of it, however long that takes, and so does
// one whose handler has set a longer time itself.
func TestPaceAnswer(t *testing.T) {
	answer := bytes.Repeat([]byte("0123456789abcdef"), 1<<20)                   // more than the buffers of two sockets
	ended := map[int]chan error{1: make(chan error, 1), 2: make(chan error, 1)} // by the protocol
	overBoth(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/own" {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
		}
		_, err := w.Write(answer)
		ended[r.ProtoMajor] <- err
	}, func(t *testing.T, url string, hc *http.Client) {
		get := func(path string) *http.Response {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+path, nil)
			require.NoError(t, err)
			res, err := hc.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = res.Body.Close() })
			return res
		}
		ended := ended[get("/").ProtoMajor] //nolint:bodyclose // the cleanup of get closes it
		select {
		case err := <-ended:
			assert.Error(t, err)
		case <-time.After(10 * limit):
			require.Fail(t, "the handler still waits for a client that does not read")
		}

		for path, pause := range map[string]time.Duration{"/": beat, "/own": 2 * limit} {
			res, got := get(path), 0 //nolint:bodyclose // the cleanup of get closes it
			for err := error(nil); err == nil; {
				var n int64
				time.Sleep(pause)
				n, err = io.CopyN(io.Discard, res.Body, 3<<20)
				got += int(n)
			}
			assert.Equal(t, len(answer), got, path)
			assert.NoError(t, <-ended, path)
		}
	})
}

// TestPaceWebSocket: a WebSocket has no limit of this kind.
func TestPaceWebSocket(t *testing.T) {
	srv := httptest.NewServer(httpserver.Pace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		typ, b, err := conn.Read(r.Context())
		if err == nil {
			_ = conn.Write(r.Context(), typ, b)
		}
		_ = conn.CloseNow()
	}), limits))
	defer srv.Close()
	conn, _, err := websocket.Dial(t.Context(), srv.URL, nil) //nolint:bodyclose // websocket.Dial owns the body
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()
	time.Sleep(2 * limit)
	require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte("hello")))
	_, b, err := conn.Read(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "hello", string(b))
}

// deadlines keeps the write deadlines of an answer: true for one, false for none.
type deadlines struct {
	*httptest.ResponseRecorder
	set []bool
}

func (d *deadlines) SetWriteDeadline(t time.Time) error {
	d.set = append(d.set, !t.IsZero())
	return nil
}

// TestPaceRest: what the server still sends when the handler has returned has the limit
// too. A handler that answers nothing itself sets none.
func TestPaceRest(t *testing.T) {
	for want, answer := range map[bool]string{true: "x", false: ""} {
		w := &deadlines{ResponseRecorder: httptest.NewRecorder()}
		httpserver.Pace(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if answer != "" {
				_, _ = io.WriteString(w, answer)
			}
		}), limits).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if want {
			assert.Equal(t, []bool{true, false, true}, w.set)
		} else {
			assert.Empty(t, w.set)
		}
	}
}
