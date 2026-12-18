package httpproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// echoWS accepts a WebSocket and echoes every message until the client closes.
func echoWS(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // the proxy owns the Origin check
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	for {
		typ, b, err := c.Read(r.Context())
		if err != nil {
			return
		}
		if c.Write(r.Context(), typ, b) != nil {
			return
		}
	}
}

// wsFront serves p on a loopback listener; done is closed when the handler
// of the last request returned, hijacked connections included.
func wsFront(t *testing.T, p *Proxy) (srv *httptest.Server, done chan struct{}) {
	t.Helper()
	done = make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.ServeHTTP(w, r)
		select {
		case <-done:
		default:
			close(done)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, done
}

// dialWS dials u with header h and returns the connection, the status of
// the handshake answer (0 without one) and the error.
func dialWS(ctx context.Context, u string, h http.Header) (*websocket.Conn, int, error) {
	c, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})
	if resp == nil {
		return c, 0, err
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	return c, resp.StatusCode, err
}

func wsURL(srv *httptest.Server) string { return "ws" + strings.TrimPrefix(srv.URL, "http") }

func wait(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
}

func TestWebSocketOrigin(t *testing.T) {
	u := newUpstream(t, echoWS)
	p, _ := loggedProxy(t, u, Config{AllowWebSocket: true})
	srv, _ := wsFront(t, p)
	ctx := t.Context()

	dial := func(origin string) (*websocket.Conn, int, error) {
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		return dialWS(ctx, wsURL(srv), h)
	}
	echo := func(c *websocket.Conn) {
		require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("hi")))
		_, b, err := c.Read(ctx)
		require.NoError(t, err)
		assert.Equal(t, "hi", string(b))
		require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
	}

	// positive controls: no Origin, and the Origin of the host it was sent to
	c, _, err := dial("")
	require.NoError(t, err)
	echo(c)
	c, _, err = dial("https://" + strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	echo(c)
	before := u.calls()
	require.Equal(t, 2, before)

	for _, origin := range []string{"https://evil.example.test", "null", "https://" + strings.TrimPrefix(srv.URL, "http://") + ".evil.example.test"} {
		_, status, err := dial(origin)
		require.Error(t, err, origin)
		assert.Equal(t, http.StatusForbidden, status, origin)
	}
	assert.Equal(t, before, u.calls(), "a refused upgrade never reaches the upstream")

	r := get("/")
	r.Host = "grafana.apps.example.test"
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header["Origin"] = []string{"https://grafana.apps.example.test", "https://grafana.apps.example.test"}
	assert.Equal(t, http.StatusForbidden, do(p, r).Code, "two Origin headers are refused")
	assert.Equal(t, before, u.calls())
}

func TestWebSocketDisabled(t *testing.T) {
	u := newUpstream(t, echoWS)
	// positive control: the same request is upgraded when allowed
	on, _ := loggedProxy(t, u, Config{AllowWebSocket: true})
	srvOn, _ := wsFront(t, on)
	c, _, err := dialWS(t.Context(), wsURL(srvOn), nil)
	require.NoError(t, err)
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
	calls := u.calls()

	off, rec := loggedProxy(t, u, Config{})
	srv, _ := wsFront(t, off)
	_, status, err := dialWS(t.Context(), wsURL(srv), nil)
	require.Error(t, err)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, calls, u.calls(), "the upstream is not called")

	r := get("/")
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "h2c")
	w := do(on, r)
	assert.Equal(t, http.StatusForbidden, w.Code, "another protocol is never tunnelled")
	assert.Equal(t, errUpgrade+"\n", w.Body.String(), "its own text, not the websocket one")
	assert.NotEqual(t, errWebSocket, errUpgrade)

	got := lines(t, off, rec)
	require.Len(t, got, 1)
	assert.Equal(t, "deny", got[0].Decision)
}

// A client's Werbot headers and cookies do not reach the upstream on the
// upgrade request either; the application's own cookie does.
func TestWebSocketStripsOnUpgrade(t *testing.T) {
	u := newUpstream(t, echoWS)
	p, _ := loggedProxy(t, u, Config{AllowWebSocket: true})
	srv, _ := wsFront(t, p)
	h := http.Header{}
	h.Set("X-Werbot-Session", "wls_secret")
	h.Set("Werbot-Token", "wlt_secret")
	h.Set("X-Forwarded-User", "root")
	h.Set("Authorization", "Bearer wls_secret")
	h.Add("Cookie", "__Host-werbot_app=appsecret; sid=1")
	c, _, err := dialWS(t.Context(), wsURL(srv), h)
	require.NoError(t, err)
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))

	got := u.last(t).Header
	for _, k := range []string{"X-Werbot-Session", "Werbot-Token", "X-Forwarded-User", "Authorization"} {
		assert.Empty(t, got.Values(k), k)
	}
	assert.Equal(t, "sid=1", got.Get("Cookie"))
	assert.Equal(t, "websocket", strings.ToLower(got.Get("Upgrade")), "the upgrade itself passes")
}

// The counter sees every data frame of a connection, whatever the sizes of
// the messages (header of 2, 4 and 10 bytes, masked or not).
func TestWebSocketFrames(t *testing.T) {
	serverDone := make(chan struct{})
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		c.SetReadLimit(1 << 20)
		for range 3 {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
		for _, n := range []int{5, 70000} {
			if c.Write(r.Context(), websocket.MessageBinary, make([]byte, n)) != nil {
				return
			}
		}
		_, _, _ = c.Read(r.Context()) // until the client closes
	})
	p, rec := loggedProxy(t, u, Config{AllowWebSocket: true})
	srv, done := wsFront(t, p)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	c, _, err := dialWS(ctx, wsURL(srv), nil)
	require.NoError(t, err)
	c.SetReadLimit(1 << 20)
	for _, n := range []int{3, 300, 70000} {
		require.NoError(t, c.Write(ctx, websocket.MessageBinary, make([]byte, n)))
	}
	for range 2 {
		_, _, err := c.Read(ctx)
		require.NoError(t, err)
	}
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
	wait(t, done)
	wait(t, serverDone)

	got := lines(t, p, rec)
	require.Len(t, got, 1)
	assert.Equal(t, http.StatusSwitchingProtocols, got[0].Status)
	assert.EqualValues(t, 3, got[0].FramesIn)
	assert.EqualValues(t, 2, got[0].FramesOut)
}

// The upstream gets its own origin in Origin on a WebSocket upgrade the
// proxy let through (apps compare Origin with Host); the port is kept only
// when it is not the default of the scheme. A plain request keeps its Origin,
// which the app's own check must see.
func TestWebSocketOriginRewritten(t *testing.T) {
	for upstreamURL, want := range map[string]string{
		"http://app.example.test:80":   "http://app.example.test",
		"http://app.example.test:8080": "http://app.example.test:8080",
	} {
		u := newUpstream(t, echoWS)
		p, _ := loggedProxy(t, u, Config{AllowWebSocket: true, Upstream: mustURL(t, upstreamURL)})
		srv, _ := wsFront(t, p)
		h := http.Header{"Origin": {"https://" + strings.TrimPrefix(srv.URL, "http://")}}
		c, _, err := dialWS(t.Context(), wsURL(srv), h)
		require.NoError(t, err, upstreamURL)
		require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
		assert.Equal(t, []string{want}, u.last(t).Header.Values("Origin"), upstreamURL)

		// a plain request: the client's Origin is not the proxy's to change
		r := get("/")
		r.Header.Set("Origin", "https://other.example.test")
		require.NotEqual(t, http.StatusForbidden, do(p, r).Code)
		assert.Equal(t, "https://other.example.test", u.last(t).Header.Get("Origin"), upstreamURL)
	}
}

// A WebSocket's frames are the activity of its session whether or not the
// session is recorded: a proxy without a query log still touches it.
func TestWebSocketActivityWithoutLog(t *testing.T) {
	p := proxyTo(t, newUpstream(t, echoWS), Config{AllowWebSocket: true})
	require.Nil(t, p.guard, "a session without a recording has no query log")
	var touches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.ServeHTTP(w, r.WithContext(gateway.WithActivity(r.Context(), func() { touches.Add(1) })))
	}))
	t.Cleanup(srv.Close)
	ctx := t.Context()

	c, _, err := dialWS(ctx, wsURL(srv), nil)
	require.NoError(t, err)
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("hi")))
	_, _, err = c.Read(ctx)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return touches.Load() >= 2 }, 5*time.Second, 5*time.Millisecond,
		"the client's frame and the echo touch the session")
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
}
