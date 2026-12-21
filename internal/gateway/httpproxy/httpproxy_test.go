package httpproxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

func TestLocationRewrite(t *testing.T) {
	var loc string
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusFound)
	})
	p := proxyTo(t, u, Config{})
	for _, c := range []struct{ name, from, want string }{
		{"upstream origin, default port", "http://app.example.test/login", frontURL + "/login"},
		{"upstream origin, explicit port", "http://APP.example.test:80/a?b=1", frontURL + "/a?b=1"},
		{"another host", "https://idp.example.test/x", "https://idp.example.test/x"},
		{"another port", "http://app.example.test:8080/x", "http://app.example.test:8080/x"},
		{"another scheme", "https://app.example.test/x", "https://app.example.test/x"},
		{"relative", "/login", "/login"},
	} {
		t.Run(c.name, func(t *testing.T) {
			loc = c.from
			w := do(p, get("/"))
			require.Equal(t, http.StatusFound, w.Code)
			assert.Equal(t, c.want, w.Header().Get("Location"))
		})
	}
	// A stream session (werbot connect) is plain HTTP on the local port.
	loc = "http://app.example.test/login"
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:10443/", nil)
	assert.Equal(t, "http://127.0.0.1:10443/login", do(p, r).Header().Get("Location"))
}

// newGuard is the Guard of a site session with rules, all of which allow.
func newGuard(t *testing.T) *dbproxy.Guard {
	t.Helper()
	return siteGuard(&gateway.Session{}, gateway.SessionHooks{PDP: &policy{rule: allowAll}}, "")
}

// A proxy without a Guard would check nothing: it is not built.
func TestNilGuardRefused(t *testing.T) {
	u := newUpstream(t, nil)
	s, _ := session(u.srv)
	cfg := Config{Upstream: plainUpstream(), Guard: freeGuard(t, s)}
	p, err := New(s, cfg)
	require.NoError(t, err, "positive control")
	require.NoError(t, p.Close())
	cfg.Guard = nil
	_, err = New(s, cfg)
	require.Error(t, err)
}

func TestAmbiguousPathWithGuard(t *testing.T) {
	u := newUpstream(t, nil)
	guarded := proxyTo(t, u, Config{Guard: newGuard(t)})

	// Positive control: a canonical path reaches the upstream unchanged.
	require.Equal(t, http.StatusOK, do(guarded, get("/a/b")).Code)
	assert.Equal(t, "/a/b", u.last(t).RequestURI)

	require.Equal(t, http.StatusOK, do(guarded, get("/a//b/./c/../d%20e?q=1")).Code)
	assert.Equal(t, "/a/b/d%20e?q=1", u.last(t).RequestURI, "the upstream gets exactly the checked path")

	before := u.calls()
	for _, class := range []string{"/a%2Fb", "/a%5cb", "/../a", "/a%252fb"} {
		w := do(guarded, get(class))
		assert.Equal(t, http.StatusBadRequest, w.Code, class)
		assert.Equal(t, "werbot: ambiguous path\n", w.Body.String())
	}
	assert.Equal(t, before, u.calls(), "an ambiguous path reached the upstream")

	// Without a rule the path is not parsed: it reaches the upstream as sent.
	plain := proxyTo(t, u, Config{})
	require.Equal(t, http.StatusOK, do(plain, get("/a%2Fb")).Code)
	assert.Equal(t, "/a%2Fb", u.last(t).RequestURI)
}

func TestProxyDialsThroughSession(t *testing.T) {
	u := newUpstream(t, nil)
	s, d := session(u.srv)
	p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: mustURL(t, "http://app.example.test:80")})
	require.NoError(t, err)
	defer func() { require.NoError(t, p.Close()) }()
	require.Equal(t, http.StatusOK, do(p, get("/")).Code)
	d.mu.Lock()
	assert.Equal(t, []string{"app.example.test:80"}, d.addrs)
	d.mu.Unlock()

	refused := &gateway.Session{Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, fmt.Errorf("%w: 127.0.0.1 is a local address", gateway.ErrTargetNotAllowed)
	}}
	p2, err := New(refused, Config{Guard: freeGuard(t, refused), Upstream: mustURL(t, "http://app.example.test:80")})
	require.NoError(t, err)
	defer func() { require.NoError(t, p2.Close()) }()
	before := u.calls()
	w := do(p2, get("/"))
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Equal(t, "werbot: upstream unavailable\n", w.Body.String())
	assert.Equal(t, before, u.calls())

	_, err = New(&gateway.Session{}, Config{Guard: freeGuard(t, &gateway.Session{}), Upstream: mustURL(t, "http://app.example.test:80")})
	assert.Error(t, err, "a session without Dial must not fall back to a direct dial")
	_, err = New(s, Config{Guard: freeGuard(t, s), Upstream: mustURL(t, "ftp://app.example.test:21")})
	assert.Error(t, err)
}

// syncBuffer is a bytes.Buffer safe for the slog handler and the test.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestProxySecretNotLogged(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const marker = "pw-marker-6f1c2a9d"
	sec := gateway.Secret{Kind: "basic", Value: []byte(`{"username":"user","password":"` + marker + `"}`)}
	encoded := base64.StdEncoding.EncodeToString([]byte("user:" + marker))
	s := &gateway.Session{Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, fmt.Errorf("dial app.example.test:80: connection refused")
	}}
	p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: mustURL(t, "http://app.example.test:80"), Injection: InjectionFor(sec)})
	require.NoError(t, err)
	defer func() { require.NoError(t, p.Close()) }()

	w := do(p, get("/"))
	require.Equal(t, http.StatusBadGateway, w.Code)
	for _, out := range []string{w.Body.String(), logs.String()} {
		assert.NotContains(t, out, marker)
		assert.NotContains(t, out, encoded)
	}
}

func TestUpstreamHostHeader(t *testing.T) {
	plain := newUpstream(t, nil)
	h2c := &upstream{}
	h2c.srv = httptest.NewUnstartedServer(h2c.handler(nil))
	h2c.srv.Config.Protocols = new(http.Protocols)
	h2c.srv.Config.Protocols.SetUnencryptedHTTP2(true)
	h2c.srv.Start()
	t.Cleanup(h2c.srv.Close)
	ca := newCA(t)
	secure := newTLSUpstream(t, ca, nil)
	for _, c := range []struct {
		name, upstream, want string
		to                   *upstream
	}{
		{"http default port omitted", "http://app.example.test:80", "app.example.test", plain},
		{"http other port kept", "http://app.example.test:8080", "app.example.test:8080", plain},
		{"h2c default port omitted", "h2c://app.example.test:80", "app.example.test", h2c},
		{"https default port omitted", "https://upstream.example.test:443", "upstream.example.test", secure},
		{"https other port kept", "https://upstream.example.test:8443", "upstream.example.test:8443", secure},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, d := session(c.to.srv)
			up := mustURL(t, c.upstream)
			tc, err := UpstreamTLS(up, ca.pem, false, gateway.Secret{})
			require.NoError(t, err)
			p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: up, TLS: tc})
			require.NoError(t, err)
			defer func() { require.NoError(t, p.Close()) }()
			require.Equal(t, http.StatusOK, do(p, get("/")).Code)
			assert.Equal(t, c.want, c.to.last(t).Host)
			d.mu.Lock()
			assert.Equal(t, []string{up.Host}, d.addrs, "the dial keeps the explicit port")
			d.mu.Unlock()
		})
	}
}

// TestUpstreamPathIsRoot: with an upstream path other than "/", every
// request path is resolved (also without a rule); one that would leave the
// upstream path is refused with 400 before the upstream, one inside it
// reaches the upstream resolved. A root upstream passes the path as sent.
func TestUpstreamPathIsRoot(t *testing.T) {
	u := newUpstream(t, nil)
	s, _ := session(u.srv)
	p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: mustURL(t, "http://app.example.test:80/base/")})
	require.NoError(t, err)
	defer func() { require.NoError(t, p.Close()) }()

	// Positive control: a path inside the upstream path, resolved.
	require.Equal(t, http.StatusOK, do(p, get("/a/b")).Code)
	assert.Equal(t, "/base/a/b", u.last(t).RequestURI)
	require.Equal(t, http.StatusOK, do(p, get("/a/../b/%2e/c?q=1")).Code)
	assert.Equal(t, "/base/b/c?q=1", u.last(t).RequestURI)

	before := u.calls()
	for _, climb := range []string{"/../admin", "/a/../../admin", "/%2e%2e/admin", "/%2E%2E/%2e%2e/admin"} {
		w := do(p, get(climb))
		assert.Equal(t, http.StatusBadRequest, w.Code, climb)
		assert.Equal(t, "werbot: ambiguous path\n", w.Body.String())
	}
	assert.Equal(t, before, u.calls(), "a path above the upstream path reached the upstream")

	// A root upstream (path "" or "/") without a rule passes the path as sent.
	for _, root := range []string{"http://app.example.test:80", "http://app.example.test:80/"} {
		rp, err := New(s, Config{Guard: freeGuard(t, s), Upstream: mustURL(t, root)})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, do(rp, get("/a/../b")).Code)
		assert.Equal(t, "/a/../b", u.last(t).RequestURI, root)
		require.NoError(t, rp.Close())
	}
}
