package gateway

import (
	"crypto/sha256"
	"net/http"
	"net/netip"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// setCheck answers every CheckAppSession of e with err; nil restores the
// live app session of the resource web.
func (e *httpsEnv) setCheck(err error) {
	e.ctl.am.Lock()
	defer e.ctl.am.Unlock()
	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		if err != nil {
			return AppSession{}, err
		}
		return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.webID}, nil
	}
}

// navigate is get with Accept text/html: a browser's navigation.
func (e *httpsEnv) navigate(t *testing.T, path, token string) frontAnswer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://web.apps.example.test"+path, nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/html")
	req.Header.Set("Cookie", httpsfront.CookieName+"="+token)
	resp, err := e.client().Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return frontAnswer{StatusCode: resp.StatusCode, Header: resp.Header}
}

// TestFrontAppSessionEnded: a cookie whose app session the server no longer
// has (NotFound: logged out, terminated, expired) is deleted; a navigation
// goes to the login, any other request gets 401. A live app session the
// policy refuses keeps its cookie and gets 403.
func TestFrontAppSessionEnded(t *testing.T) {
	e := newHTTPSEnv(t, nil)
	resp, _ := e.get(t, "/", appToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")

	e.setCheck(connect.NewError(connect.CodeNotFound, nil))
	nav := e.navigate(t, "/d", "app-token-ended")
	assert.Equal(t, http.StatusFound, nav.StatusCode)
	assert.Equal(t, "/.werbot/login?next=%2Fd", nav.Header.Get("Location"))
	assert.Contains(t, nav.Header.Get("Set-Cookie"), "Max-Age=0", "the cookie is deleted")
	resp, body := e.get(t, "/d", "app-token-ended")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, "werbot: authentication required\n", body)
	assert.Contains(t, resp.Header.Get("Set-Cookie"), "Max-Age=0")

	e.setCheck(nil)
	e.f.setPolicy(compileTest(t, e.m, pipePolicies+`
forbid (principal, action, resource == Werbot::Resource::"rweb");`, nil, res{"rweb", "web", "webapp"}))
	nav = e.navigate(t, "/", "app-token-live")
	assert.Equal(t, http.StatusForbidden, nav.StatusCode, "a policy denial of a live app session")
	assert.Empty(t, nav.Header.Values("Set-Cookie"), "the cookie stays")
}

// TestHTTPSCheckAppSessionEnded: the adapter's check answers the front's
// ErrAppSessionEnded only for an app session the server does not have;
// any other refusal stays a denial, an unreachable server not ready.
func TestHTTPSCheckAppSessionEnded(t *testing.T) {
	e := newHTTPEnv(t)
	a := httpsApps{p: e.p}
	check := func(err error) error {
		e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) { return AppSession{}, err }
		return a.CheckAppSession(t.Context(), [32]byte{}, netip.Addr{})
	}
	assert.ErrorIs(t, check(connect.NewError(connect.CodeNotFound, nil)), httpsfront.ErrAppSessionEnded)
	assert.ErrorIs(t, check(connect.NewError(connect.CodePermissionDenied, nil)), httpsfront.ErrDenied)
	assert.ErrorIs(t, check(connect.NewError(connect.CodeUnavailable, nil)), httpsfront.ErrNotReady)
	assert.ErrorIs(t, check(errAppAnswer), httpsfront.ErrDenied, "an answer the gateway cannot trust")
	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) { return AppSession{}, nil }
	assert.NoError(t, a.CheckAppSession(t.Context(), [32]byte{}, netip.Addr{}))
}

// TestFrontLogoutAfterPolicyDenial: logout revokes the app session on the
// server even while the policy refuses the application; the cookie then
// goes to the login, also once the policy allows the application again.
func TestFrontLogoutAfterPolicyDenial(t *testing.T) {
	e := newHTTPSEnv(t, nil)
	tun := e.tun
	live := e.ctl.check
	e.ctl.am.Lock()
	e.ctl.check = func(hash [32]byte, ip netip.Addr) (AppSession, error) { // the server: a revoked app session is gone
		if tun.isRevoked(hash) {
			return AppSession{}, connect.NewError(connect.CodeNotFound, nil)
		}
		return live(hash, ip)
	}
	e.ctl.am.Unlock()
	resp, _ := e.get(t, "/", appToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")

	allowed := compileTest(t, e.m, pipePolicies, nil, res{"rweb", "web", "webapp"})
	e.f.setPolicy(compileTest(t, e.m, pipePolicies+`
forbid (principal, action, resource == Werbot::Resource::"rweb");`, nil, res{"rweb", "web", "webapp"}))
	resp, _ = e.get(t, "/", "app-token-denied")
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "the policy refuses the application")

	resp, _ = e.get(t, "/.werbot/logout", "app-token-denied")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Set-Cookie"), "Max-Age=0")
	assert.True(t, tun.isRevoked(sha256.Sum256([]byte("app-token-denied"))), "the app session is revoked on the server")

	e.f.setPolicy(allowed)
	nav := e.navigate(t, "/", "app-token-denied")
	assert.Equal(t, http.StatusFound, nav.StatusCode, "the revoked cookie goes to the login")
	assert.Equal(t, "/.werbot/login?next=%2F", nav.Header.Get("Location"))
}
