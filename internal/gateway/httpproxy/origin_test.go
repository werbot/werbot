package httpproxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const appOrigin = "https://grafana.apps.example.test"

// withOrigin is a request of method to the front, from the page origin ("" sends none).
func withOrigin(method, origin string) *http.Request {
	r := httptest.NewRequest(method, frontURL+"/api/x", strings.NewReader("a=1"))
	r.RemoteAddr = "198.51.100.7:40000"
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	return r
}

// An unsafe request whose Origin is not the app's own is refused before the
// upstream; one from its own origin passes with the upstream's origin in
// Origin; one without Origin passes as it is; a safe method is not judged.
func TestUnsafeMethodOrigin(t *testing.T) {
	u := newUpstream(t, nil)
	p, rec := loggedProxy(t, u, Config{})

	// positive controls first
	require.Equal(t, http.StatusOK, do(p, withOrigin(http.MethodPost, appOrigin)).Code)
	assert.Equal(t, []string{"http://app.example.test"}, u.last(t).Header.Values("Origin"), "rewritten to the upstream origin")
	require.Equal(t, http.StatusOK, do(p, withOrigin(http.MethodPost, "")).Code)
	assert.Empty(t, u.last(t).Header.Values("Origin"), "no Origin stays none")
	require.Equal(t, http.StatusOK, do(p, withOrigin(http.MethodGet, "https://other.example.test")).Code)
	assert.Equal(t, "https://other.example.test", u.last(t).Header.Get("Origin"), "a safe method keeps its Origin")
	calls := u.calls()

	foreign := []string{"null", "https://other.example.test", "https://wiki.apps.example.test", // another site, another app of the domain
		"https://grafana.apps.example.test:8443", "https://grafana.apps.example.test.evil.example.test"}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, o := range foreign {
			w := do(p, withOrigin(m, o))
			assert.Equal(t, http.StatusForbidden, w.Code, m+" "+o)
			assert.Equal(t, errOrigin+"\n", w.Body.String(), m+" "+o)
		}
	}
	assert.Equal(t, calls, u.calls(), "a refused request never reaches the upstream")

	got := lines(t, p, rec)
	require.Len(t, got, 3+len(foreign)*4)
	for _, e := range got[3:] {
		assert.Equal(t, "deny", e.Decision)
		assert.Equal(t, http.StatusForbidden, e.Status)
	}
}

// Browsers send "Connection: keep-alive, Upgrade"; it is an upgrade like the
// bare "Upgrade" for the refusal checks as it is for the tunnel.
func TestUpgradeConnectionTokenList(t *testing.T) {
	u := newUpstream(t, echoWS)
	off, _ := loggedProxy(t, u, Config{})
	on, _ := loggedProxy(t, u, Config{AllowWebSocket: true})
	upgrade := func(origin string) *http.Request {
		r := withOrigin(http.MethodGet, origin)
		r.Header.Set("Connection", "keep-alive, Upgrade")
		r.Header.Set("Upgrade", "websocket")
		return r
	}
	assert.Equal(t, errWebSocket+"\n", do(off, upgrade("")).Body.String(), "disabled")
	assert.Equal(t, errOrigin+"\n", do(on, upgrade("https://other.example.test")).Body.String(), "foreign Origin")
	assert.Equal(t, errOrigin+"\n", do(on, upgrade("https://grafana.apps.example.test:8443")).Body.String(), "same host, other port")
	h2c := upgrade("")
	h2c.Header.Set("Upgrade", "h2c")
	assert.Equal(t, errUpgrade+"\n", do(on, h2c).Body.String(), "another protocol")
	assert.Zero(t, u.calls())
}

// The Origin of a checked request must also have the scheme the request
// came in with: https on the https front, http on a local port.
func TestOriginScheme(t *testing.T) {
	u := newUpstream(t, nil)
	p, _ := loggedProxy(t, u, Config{})
	require.Equal(t, http.StatusOK, do(p, withOrigin(http.MethodPost, appOrigin)).Code, "the front's own https origin")
	w := do(p, withOrigin(http.MethodPost, "http://grafana.apps.example.test"))
	assert.Equal(t, http.StatusForbidden, w.Code, "the same host over http")

	local := func(origin string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:10443/api/x", strings.NewReader("a=1"))
		r.Header.Set("Origin", origin)
		return r
	}
	require.Equal(t, http.StatusOK, do(p, local("http://127.0.0.1:10443")).Code, "a local port's own http origin")
	assert.Equal(t, http.StatusForbidden, do(p, local("https://127.0.0.1:10443")).Code, "a local port over https")
}
