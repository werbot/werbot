package httpsfront

import (
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const html = "text/html,application/xhtml+xml"

// checkCookie asserts the exact attributes of a Werbot cookie and returns
// its value.
func checkCookie(t *testing.T, resp answer, name string, maxAge int) string {
	t.Helper()
	c := cookieOf(t, resp, name)
	assert.Equal(t, "/", c.Path)
	assert.Empty(t, c.Domain, "a __Host- cookie has no Domain")
	assert.True(t, c.Secure)
	assert.True(t, c.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.Equal(t, maxAge, c.MaxAge)
	return c.Value
}

func TestLoginRedirect(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/d?x=1", "Accept", html)
	require.Equal(t, http.StatusFound, resp.StatusCode, "a browser without a session goes to the login")
	assert.Equal(t, "/.werbot/login?next=%2Fd%3Fx%3D1", resp.Header.Get("Location"))

	resp, body := e.get(t, appURL+"/api/x", "Accept", "application/json")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "an API client is not redirected")
	assert.Equal(t, "werbot: authentication required\n", body)
	resp, _ = e.do(t, http.MethodPost, appURL+"/d", "Accept", html)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "only a GET is redirected")

	resp, _ = e.get(t, appURL+"/.werbot/login?next=%2Fd", "Accept", html)
	require.Equal(t, http.StatusFound, resp.StatusCode)
	state := checkCookie(t, resp, StateCookie, 60)
	assert.Len(t, state, 43)
	loc, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, webURL+"/apps/"+grafana.ResourceID.String()+"/open", loc.Scheme+"://"+loc.Host+loc.Path)
	assert.Equal(t, url.Values{"state": {state}, "next": {"/d"}}, loc.Query())

	for _, next := range []string{"//other.example.test/x", "https://other.example.test/x", `/\other.example.test`} {
		resp, _ = e.get(t, appURL+"/.werbot/login?next="+url.QueryEscape(next), "Accept", html)
		loc, err = url.Parse(resp.Header.Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, "/", loc.Query().Get("next"), next)
	}
	opens, _, _ := e.sessions.snapshot()
	assert.Empty(t, opens)
}

// login runs /.werbot/login and returns the state cookie header it set.
func (e *env) login(t *testing.T) string {
	t.Helper()
	resp, _ := e.get(t, appURL+"/.werbot/login?next=%2Fd", "Accept", html)
	return StateCookie + "=" + cookieOf(t, resp, StateCookie).Value
}

// issue registers code for the state cookie header, as OpenApp does.
func (e *env) issue(code, stateHeader string) {
	e.ctl.mu.Lock()
	defer e.ctl.mu.Unlock()
	e.ctl.codes[code] = strings.TrimPrefix(stateHeader, StateCookie+"=")
}

func TestCallbackSetsCookie(t *testing.T) {
	e := newEnv(t, nil)
	e.ctl.expires = e.clock.Now().Add(90 * time.Minute)
	state := e.login(t)
	e.issue("c1", state)
	resp, _ := e.get(t, appURL+"/.werbot/callback?code=c1&next=%2Fd%2Fx%3Fy%3D1", "Cookie", state)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/d/x?y=1", resp.Header.Get("Location"))
	assert.Equal(t, "app-token-c1", checkCookie(t, resp, CookieName, 90*60))
	assert.Equal(t, -1, cookieOf(t, resp, StateCookie).MaxAge, "the state cookie is deleted")
	require.Len(t, e.ctl.redeemed(), 1)
	assert.Equal(t, Redeem{Code: "c1", State: strings.TrimPrefix(state, StateCookie+"="), ResourceID: grafana.ResourceID,
		ClientIP: e.ctl.redeemed()[0].ClientIP}, e.ctl.redeemed()[0])
	assert.True(t, e.ctl.redeemed()[0].ClientIP.IsLoopback())

	resp, body := e.get(t, appURL+"/d/x", "Cookie", appCookie("app-token-c1"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "the cookie opens the app")
	assert.Equal(t, "app grafana", body)

	for _, next := range []string{"//other.example.test/x", "https://other.example.test", ""} {
		state := e.login(t)
		e.issue("c-"+next, state)
		resp, _ := e.get(t, appURL+"/.werbot/callback?code="+url.QueryEscape("c-"+next)+"&next="+url.QueryEscape(next), "Cookie", state)
		require.Equal(t, http.StatusSeeOther, resp.StatusCode, next)
		assert.Equal(t, "/", resp.Header.Get("Location"), next)
	}
}

// TestCallbackRequiresStateCookie: a code is redeemed only with the state
// cookie of the browser that started the login; without one the server is
// not asked (the code stays unspent), with another browser's the server
// refuses it and it stays unspent.
func TestCallbackRequiresStateCookie(t *testing.T) {
	e := newEnv(t, nil)
	state := e.login(t)
	e.issue("c1", state)
	for _, cookie := range []string{"", StateCookie + "=short", CookieName + "=app-token-x"} {
		resp, body := e.get(t, appURL+"/.werbot/callback?code=c1", "Cookie", cookie)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, cookie)
		assert.Equal(t, "werbot: login expired, open the application from Werbot again\n", body)
	}
	assert.Empty(t, e.ctl.redeemed(), "the server is not asked without a state cookie")

	other := e.login(t)
	resp, _ := e.get(t, appURL+"/.werbot/callback?code=c1", "Cookie", other)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "another browser's state")
	for _, c := range resp.Cookies() {
		assert.NotEqual(t, CookieName, c.Name)
	}
	resp, _ = e.get(t, appURL+"/.werbot/callback?code=c1", "Cookie", state)
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode, "the code was not spent by the refusals")
}

// TestLogout: logout revokes the app session of the cookie on the server,
// ends its live session on this instance with ErrLogout, deletes the cookie
// and returns to Werbot; it never opens a session. A revoke that does not
// reach the server answers 503 and keeps the cookie.
func TestLogout(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = e.do(t, http.MethodPost, appURL+"/.werbot/logout", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, webURL+"/", resp.Header.Get("Location"))
	assert.Equal(t, -1, cookieOf(t, resp, CookieName).MaxAge)
	opens, ends, _ := e.sessions.snapshot()
	assert.Equal(t, []error{ErrLogout}, ends, "the live session ends with logout")
	assert.Len(t, opens, 1)

	resp, _ = e.get(t, appURL+"/.werbot/logout", "Cookie", appCookie("app-token-2"))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, "without a live session")
	opens, ends, calls := e.sessions.snapshot()
	assert.Equal(t, []string{"grafana app-token-1"}, opens, "logout opens no session")
	assert.Equal(t, []error{ErrLogout}, ends)
	assert.Equal(t, 1, calls, "logout reaches no app")
	assert.Equal(t, [][32]byte{sha256.Sum256([]byte("app-token-1")), sha256.Sum256([]byte("app-token-2"))}, e.ctl.revoked(),
		"both app sessions are revoked on the server")

	e.ctl.set(func(c *fakeControl) { c.revokeErr = ErrNotReady })
	resp, body := e.get(t, appURL+"/.werbot/logout", "Cookie", appCookie("app-token-3"))
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "werbot: gateway is not ready, try again later\n", body)
	assert.Empty(t, resp.Header.Values("Set-Cookie"), "the cookie stays for another logout")
}

// TestAppSecretsNeverLogged: the state, the login code and the app token
// appear in no log line of a login, a request and a logout.
func TestAppSecretsNeverLogged(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newEnv(t, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	state := e.login(t)
	e.issue("code-secret", state)
	resp, _ := e.get(t, appURL+"/.werbot/callback?code=code-secret", "Cookie", state)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, "positive control: the login works")
	resp, _ = e.get(t, appURL+"/", "Cookie", appCookie("app-token-code-secret"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = e.get(t, appURL+"/.werbot/callback?code=code-secret", "Cookie", state)
	_, _ = e.get(t, appURL+"/", "Cookie", appCookie("forged-secret"))
	_, _ = e.get(t, appURL+"/.werbot/logout", "Cookie", appCookie("app-token-code-secret"))

	for _, secret := range []string{strings.TrimPrefix(state, StateCookie+"="), "code-secret", "forged-secret"} {
		assert.NotContains(t, logs.String(), secret)
	}
}

// TestWerbotMethods: login and callback answer only GET and HEAD, logout
// also POST; another method changes nothing.
func TestWerbotMethods(t *testing.T) {
	e := newEnv(t, nil)
	state := e.login(t)
	e.issue("c1", state)
	for _, path := range []string{"/.werbot/login?next=%2Fd", "/.werbot/callback?code=c1"} {
		resp, body := e.do(t, http.MethodPost, appURL+path, "Cookie", state)
		assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode, path)
		assert.Equal(t, "GET, HEAD", resp.Header.Get("Allow"), path)
		assert.Equal(t, "werbot: method not allowed\n", body, path)
		assert.Empty(t, resp.Cookies(), path)
	}
	assert.Empty(t, e.ctl.redeemed(), "a refused callback redeems nothing")

	resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = e.do(t, http.MethodPut, appURL+"/.werbot/logout", "Cookie", appCookie("app-token-1"))
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	assert.Equal(t, "GET, HEAD, POST", resp.Header.Get("Allow"))
	_, ends, _ := e.sessions.snapshot()
	assert.Empty(t, ends, "a refused logout ends no session")

	resp, _ = e.get(t, appURL+"/.werbot/callback?code=c1", "Cookie", state)
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode, "the code was not spent by the refused POST")
}

// TestCallbackOutage: a code the server cannot redeem for an outage answers
// 503, not a login that expired; the code stays unspent.
func TestCallbackOutage(t *testing.T) {
	e := newEnv(t, nil)
	state := e.login(t)
	e.issue("c1", state)
	e.ctl.set(func(c *fakeControl) { c.redeemErr = ErrNotReady })
	resp, body := e.get(t, appURL+"/.werbot/callback?code=c1", "Cookie", state)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "werbot: gateway is not ready, try again later\n", body)

	e.ctl.set(func(c *fakeControl) { c.redeemErr = nil })
	resp, _ = e.get(t, appURL+"/.werbot/callback?code=c1", "Cookie", state)
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode, "the code was not spent")
}
