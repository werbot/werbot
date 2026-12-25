package httpsfront

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const apiURL = "https://api." + domain

// On a route that takes a bearer token the cookie of a browser counts for
// nothing, whatever else the request carries: another application of the domain
// could make a browser send it. The other routes keep it.
func TestBearerRouteIgnoresCookie(t *testing.T) {
	e := newEnv(t, nil)
	cookie := appCookie("app-token-cookie")
	resp, _ := e.get(t, appURL+"/", "Cookie", cookie)
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the cookie opens another application")

	for name, accept := range map[string]string{"a client": "application/json", "a browser": "text/html"} {
		resp, body := e.get(t, apiURL+"/version", "Cookie", cookie, "Accept", accept)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, name)
		assert.Equal(t, "werbot: authentication required\n", body, name)
		assert.Empty(t, resp.Cookies(), name)
	}
	resp, _ = e.get(t, apiURL+"/version", "Cookie", cookie, "Authorization", "Bearer app-token-1")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = e.get(t, apiURL+"/version", "Cookie", cookie, TokenHeader, "app-token-cli")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	opens, _, _ := e.sessions.snapshot()
	assert.Equal(t, []string{"grafana app-token-cookie", "api app-token-1", "api app-token-cli"}, opens, "the token, not the cookie")
}

// A route that takes a bearer token has none of the login pages, which work
// with cookies only.
func TestBearerRouteHasNoLogin(t *testing.T) {
	e := newEnv(t, nil)
	for page, code := range map[string]int{"login": http.StatusFound, "callback": http.StatusForbidden, "logout": http.StatusSeeOther} {
		resp, _ := e.get(t, appURL+"/.werbot/"+page)
		require.Equal(t, code, resp.StatusCode, "positive control: %s of another application", page)
		resp, _ = e.get(t, apiURL+"/.werbot/"+page, "Cookie", appCookie("app-token-1"), "Authorization", "Bearer app-token-1")
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, page)
		assert.Empty(t, resp.Cookies(), page)
	}
	opens, _, _ := e.sessions.snapshot()
	assert.Empty(t, opens)
	assert.Empty(t, e.ctl.revoked())
}

// A bearer token whose app session is over gets 401, never a login or a cookie,
// also in a client that would show a page; a refused one gets 403 and a session
// that did not start 503, as on any other route.
func TestBearerRefusals(t *testing.T) {
	e := newEnv(t, nil)
	get := func(token string) (answer, string) {
		t.Helper()
		return e.get(t, apiURL+"/version", "Authorization", "Bearer "+token, "Accept", html)
	}
	resp, _ := get("app-token-1")
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control")
	for token, want := range map[string]struct {
		code int
		body string
	}{
		"ended-1": {http.StatusUnauthorized, "werbot: authentication required\n"},
		"forged":  {http.StatusForbidden, "werbot: access denied\n"},
	} {
		resp, body := get(token)
		assert.Equal(t, want.code, resp.StatusCode, token)
		assert.Equal(t, want.body, body, token)
		assert.Empty(t, resp.Cookies(), token)
	}
	e.sessions.noStart = true
	resp, body := get("app-token-2")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, ErrNotReady.Error()+"\n", body)
}
