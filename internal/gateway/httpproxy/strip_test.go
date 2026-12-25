package httpproxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// variants are the spellings of a header name a client may send: as
// listed, lower case, upper case and with "_" for "-".
func variants(name string) []string {
	return []string{name, strings.ToLower(name), strings.ToUpper(name), strings.ReplaceAll(name, "-", "_")}
}

// valuesStrip is the strip table of the spec (global-constraints Values
// "Strip"), kept apart from DefaultStrip so a change to either shows.
var valuesStrip = []string{
	"X-Forwarded-*", "Forwarded", "X-Real-Ip", "X-Webauth-*", "Remote-User*", "X-Remote-User*",
	"X-Werbot-*", "Werbot-Token", "X-Pomerium-*", "Cf-Access-*", "Es-Security-Runas-User",
	"Es-Client-Authentication", "X-Pgadmin-Webserver-Secret", "X-Auth-Request-*", "Proxy-Authorization",
}

func TestStripTrustedHeaders(t *testing.T) {
	assert.Equal(t, valuesStrip, DefaultStrip, "DefaultStrip differs from the spec's strip table")
	u := newUpstream(t, nil)
	p := proxyTo(t, u, Config{})

	// Positive control: an ordinary header reaches the upstream.
	r := get("/")
	r.Header.Set("X-Custom", "kept")
	require.Equal(t, http.StatusOK, do(p, r).Code)
	assert.Equal(t, "kept", u.last(t).Header.Get("X-Custom"))

	r = get("/")
	r.RemoteAddr = "127.0.0.1:40000" // what a stream session's server sees; the client is Session.ClientIP
	r.Header.Set("X-Custom", "kept")
	for _, entry := range valuesStrip {
		for _, name := range []string{strings.TrimSuffix(entry, "*"), strings.Replace(entry, "*", "-Test", 1)} {
			for _, v := range variants(name) {
				r.Header[v] = []string{"trusted-value"}
			}
		}
	}
	require.Equal(t, http.StatusOK, do(p, r).Code)
	got := u.last(t)
	for name, vs := range got.Header {
		for _, v := range vs {
			assert.NotContains(t, v, "trusted-value", "header %s reached the upstream", name)
		}
	}
	assert.Equal(t, "kept", got.Header.Get("X-Custom"))
	assert.Equal(t, "198.51.100.7", got.Header.Get("X-Forwarded-For"))
	assert.Equal(t, "https", got.Header.Get("X-Forwarded-Proto"))
	assert.Equal(t, "grafana.apps.example.test", got.Header.Get("X-Forwarded-Host"))
}

func TestStripExtra(t *testing.T) {
	h := http.Header{"X_tenant_id": {"1"}, "X-Tenant-Group": {"2"}, "X-Other": {"3"}}
	Strip(h, []string{"X-Tenant-Id", "x-tenant-g*"})
	assert.Equal(t, http.Header{"X-Other": {"3"}}, h)
}

func TestWerbotCredentialsNotForwarded(t *testing.T) {
	u := newUpstream(t, nil)
	p := proxyTo(t, u, Config{})

	// Positive control: the client's own cookies reach the upstream.
	r := get("/")
	r.Header.Set("Cookie", "theme=dark; lang=en")
	require.Equal(t, http.StatusOK, do(p, r).Code)
	assert.Equal(t, "theme=dark; lang=en", u.last(t).Header.Get("Cookie"))

	r = get("/")
	r.Header.Add("Cookie", "__Host-werbot_app=session-value; theme=dark")
	r.Header.Add("Cookie", "__Host-werbot_state=state-value; __HOST-WERBOT_APP=other-value; lang=en")
	r.Header.Set("Werbot-Token", "token-value")
	r.Header.Set("X-Werbot-Session", "wls_local-value")
	require.Equal(t, http.StatusOK, do(p, r).Code)
	got := u.last(t)
	assert.Equal(t, []string{"theme=dark; lang=en"}, got.Header.Values("Cookie"))
	assert.Empty(t, got.Header.Get("Werbot-Token"))
	assert.Empty(t, got.Header.Get("X-Werbot-Session"))

	// Only Werbot cookies: no Cookie header is left.
	r = get("/")
	r.Header.Set("Cookie", "__Host-werbot_app=session-value")
	require.Equal(t, http.StatusOK, do(p, r).Code)
	assert.Empty(t, u.last(t).Header.Values("Cookie"))
}

func TestLocalTokenStripped(t *testing.T) {
	u := newUpstream(t, nil)
	pass := proxyTo(t, u, Config{PassAuthorization: true})

	// Positive control: another bearer token passes with the flag.
	r := get("/")
	r.Header.Set("Authorization", "Bearer client-token")
	require.Equal(t, http.StatusOK, do(pass, r).Code)
	assert.Equal(t, "Bearer client-token", u.last(t).Header.Get("Authorization"))

	for _, v := range []string{"Bearer wls_local-session-token", "bearer wls_local-session-token", "Bearer\twls_local-session-token", "Bearer  wls_local-session-token"} {
		r = get("/")
		r.Header.Set("Authorization", v)
		require.Equal(t, http.StatusOK, do(pass, r).Code)
		assert.Empty(t, u.last(t).Header.Values("Authorization"))
	}

	key := proxyTo(t, u, Config{PassAuthorization: true, Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte("api-key-value")})})
	r = get("/")
	r.Header.Set("Authorization", "Bearer wls_local-session-token")
	require.Equal(t, http.StatusOK, do(key, r).Code)
	assert.Equal(t, []string{"Bearer api-key-value"}, u.last(t).Header.Values("Authorization"))
}

func TestAuthorizationPassFlag(t *testing.T) {
	u := newUpstream(t, nil)
	pass := proxyTo(t, u, Config{PassAuthorization: true})
	r := get("/")
	r.Header.Set("Authorization", "Basic Y2xpZW50OnB3")
	require.Equal(t, http.StatusOK, do(pass, r).Code)
	assert.Equal(t, "Basic Y2xpZW50OnB3", u.last(t).Header.Get("Authorization"))

	off := proxyTo(t, u, Config{})
	r = get("/")
	r.Header.Set("Authorization", "Basic Y2xpZW50OnB3")
	require.Equal(t, http.StatusOK, do(off, r).Code)
	assert.Empty(t, u.last(t).Header.Values("Authorization"))

	for name, sec := range map[string]gateway.Secret{
		"basic":   {Kind: "basic", Value: []byte(`{"username":"u","password":"p"}`)},
		"api_key": {Kind: "api_key", Value: []byte("t")},
	} {
		t.Run(name, func(t *testing.T) {
			p := proxyTo(t, u, Config{PassAuthorization: true, Injection: InjectionFor(sec)})
			r := get("/")
			r.Header.Set("Authorization", "Basic Y2xpZW50OnB3")
			require.Equal(t, http.StatusOK, do(p, r).Code)
			got := u.last(t).Header.Values("Authorization")
			require.Len(t, got, 1)
			assert.NotEqual(t, "Basic Y2xpZW50OnB3", got[0])
		})
	}
}

func TestUpstreamCannotSetWerbotCookie(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		for _, c := range []string{
			"theme=dark; Path=/",
			"__Host-werbot_app=upstream-value; Path=/; Secure",
			"__Secure-werbot_x=1; Secure",
			"werbot_y=1",
			"WERBOT_Z=1",
			" werbot_w=1",
			"lang=en",
		} {
			w.Header().Add("Set-Cookie", c)
		}
	})
	p := proxyTo(t, u, Config{})
	w := do(p, get("/"))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []string{"theme=dark; Path=/", "lang=en"}, w.Header().Values("Set-Cookie"))
}
