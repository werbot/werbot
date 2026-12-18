package siteconnector

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// The JWT assertion is sent when the resource asks for it and not otherwise.
func TestSiteConnectorAssertion(t *testing.T) {
	for _, jwt := range []bool{false, true} {
		e := newEnv(t, func(c *sitev1.Config) { c.Jwt = jwt }, nil)
		e.s.Kind = gateway.KindHTTP
		ctx := gateway.WithHooks(t.Context(), gateway.SessionHooks{Assertion: func(context.Context) (gateway.Secret, error) {
			return gateway.Secret{Kind: "jwt", Value: []byte(testJWT(time.Now().Add(5 * time.Minute)))}, nil
		}})
		hd, err := New().Handler(ctx, e.s)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		hd.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://app.apps.example.test/", nil))
		require.Equal(t, http.StatusOK, w.Code)
		got := e.requests()[0].Header.Get("X-Werbot-Jwt-Assertion")
		if jwt {
			assert.NotEmpty(t, got)
		} else {
			assert.Empty(t, got)
		}
		require.NoError(t, hd.(io.Closer).Close())
	}
	// jwt without the hook is a configuration error, not a session without assertion
	e := newEnv(t, func(c *sitev1.Config) { c.Jwt = true }, nil)
	_, err := New().Handler(t.Context(), e.s)
	require.Error(t, err)
}

// WebSocket frames are activity of the session: a WebSocket-only app does not
// idle out while it is used. Control frames and silence are not.
func TestSiteWebSocketActivity(t *testing.T) {
	e := newEnv(t, func(c *sitev1.Config) { c.AllowWebsocket = true }, func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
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
	})
	e.s.Kind = gateway.KindHTTP
	hd, err := New().Handler(t.Context(), e.s)
	require.NoError(t, err)
	var touches int
	var mu sync.Mutex
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd.ServeHTTP(w, r.WithContext(gateway.WithActivity(r.Context(), func() { mu.Lock(); touches++; mu.Unlock() })))
	}))
	defer front.Close()
	count := func() int { mu.Lock(); defer mu.Unlock(); return touches }

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(front.URL, "http"), nil)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	before := count() // the handshake has no data frame
	for range 3 {
		require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("hi")))
		_, _, err = c.Read(ctx)
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return count()-before >= 6 }, 5*time.Second, 5*time.Millisecond,
		"every data frame, both ways, is activity")
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
	require.NoError(t, hd.(io.Closer).Close())
}

// An https upstream is verified: a certificate that is not trusted answers
// 502 unless the resource sets tls_skip_verify.
func TestSiteConnectorUpstreamTLS(t *testing.T) {
	for _, skip := range []bool{false, true} {
		e := newEnv(t, func(c *sitev1.Config) { c.Upstream = "https://app.example.test:443"; c.TlsSkipVerify = skip }, nil)
		e.up.Close()
		e.up = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "pong") }))
		t.Cleanup(e.up.Close)
		e.s.Kind = gateway.KindHTTP
		hd, err := New().Handler(t.Context(), e.s)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		hd.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://app.apps.example.test/", nil))
		if skip {
			assert.Equal(t, http.StatusOK, w.Code)
		} else {
			assert.Equal(t, http.StatusBadGateway, w.Code)
		}
		require.NoError(t, hd.(io.Closer).Close())
	}
}

// Without allow_websocket the upgrade is refused before the upstream is called.
func TestSiteWebSocketRefusedByDefault(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.s.Kind = gateway.KindHTTP
	hd, err := New().Handler(t.Context(), e.s)
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodGet, "https://app.apps.example.test/ws", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	w := httptest.NewRecorder()
	hd.ServeHTTP(w, r)
	assert.GreaterOrEqual(t, w.Code, http.StatusBadRequest)
	assert.Empty(t, e.requests(), "the upstream is not called")
	require.NoError(t, hd.(io.Closer).Close())
}

// testJWT is a token with an exp claim; the signature is never read.
func testJWT(exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"ES256"}`)) + "." + enc([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix()))) + ".sig"
}
