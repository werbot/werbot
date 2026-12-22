package oauth_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestAppAuthorizeRedirectsToLogin: a request of an application client goes
// to the page without a screen and is stored as an app request with its nonce.
func TestAppAuthorizeRedirectsToLogin(t *testing.T) {
	s := newLoginStand(t)
	id := s.start(t, nil)
	var kind, client, nonce, state string
	var scopes []string
	require.NoError(t, s.pool.QueryRow(t.Context(),
		"SELECT client_kind, client_id, nonce, state, scopes FROM oauth_auth_request WHERE id = $1 AND resource IS NULL AND user_id IS NULL", id).
		Scan(&kind, &client, &nonce, &state, &scopes))
	assert.Equal(t, []string{oauth.ClientKindApp, s.client, "n-1", "st-1"}, []string{kind, client, nonce, state})
	assert.Equal(t, []string{"openid", "email", "profile", "groups"}, scopes)

	id = s.start(t, url.Values{"nonce": {}})
	var none bool
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT nonce IS NULL FROM oauth_auth_request WHERE id = $1", id).Scan(&none))
	assert.True(t, none, "no nonce is none")
}

// TestAppAuthorizeRedirectExact: a redirect_uri is compared as a string with
// the registered ones; any difference is a 400 page without a redirect.
func TestAppAuthorizeRedirectExact(t *testing.T) {
	s := newLoginStand(t)
	_, challenge := pkce()
	second := testAppOrigin + "/second"
	s.setClient(t, s.fx, s.site, true, testAppRedirect, second)
	s.start(t, nil)
	s.start(t, url.Values{"redirect_uri": {second}})
	for name, uri := range map[string]string{
		"other path": testAppOrigin + "/other", "longer path": testAppRedirect + "/", "query": testAppRedirect + "?x=1",
		"origin": testAppOrigin + "/", "letter case": strings.ToUpper(testAppRedirect), "other host": "https://other.example.test/login/cb",
		"plain http": "http" + strings.TrimPrefix(testAppRedirect, "https"), "loopback": testRedirect, "empty": "",
	} {
		s.refused(t, name, s.appURL(challenge, url.Values{"redirect_uri": {uri}}))
	}
}

// TestAppAuthorizeTargetStrict: one known client_id and one redirect_uri,
// while applications are served; else a 400 without a redirect. No client
// metadata document is ever fetched for an application client.
func TestAppAuthorizeTargetStrict(t *testing.T) {
	s := newLoginStand(t)
	_, challenge := pkce()
	s.start(t, nil)
	unknown := oauth.AppClientPrefix + strings.Repeat("a", 26)
	for name, extra := range map[string]url.Values{
		"two client ids":      {"client_id": {s.client, s.client}},
		"another client id":   {"client_id": {s.client, oauth.ClientCLI}},
		"after another":       {"client_id": {oauth.ClientCLI, s.client}},
		"two redirect_uris":   {"redirect_uri": {testAppRedirect, testAppRedirect}},
		"no redirect_uri":     {"redirect_uri": {}},
		"unknown client":      {"client_id": {unknown}},
		"prefix alone":        {"client_id": {oauth.AppClientPrefix}},
		"other response type": {"response_type": {"id_token"}},
	} {
		s.refused(t, name, s.appURL(challenge, extra))
	}
	assert.Zero(t, s.doc.hits.Load(), "a document was fetched")

	_, off := serveWith(t, s.pool, s.keys, nil, "", s.doc.resolver(s.pool)) // Apps nil
	on := s.srv
	s.srv = off
	s.refused(t, "applications not served", s.appURL(challenge, nil))
	authorize(t, off, challenge, nil) // werbot-cli still works there

	s.srv = on
	exec(t, s.stand, "DELETE FROM oidc_app_client")
	s.refused(t, "deleted client", s.appURL(challenge, nil))
}

// TestAppAuthorizeRequiresPKCE: a client with PKCE needs an S256 challenge;
// the error goes to its registered redirect_uri with state and iss.
func TestAppAuthorizeRequiresPKCE(t *testing.T) {
	s := newLoginStand(t)
	_, challenge := pkce()
	s.start(t, nil)
	before := s.requests(t)
	code, loc := location(t, s.appURL(challenge, noPKCE))
	assert.Equal(t, http.StatusFound, code)
	assert.Equal(t, testAppRedirect, loc.Scheme+"://"+loc.Host+loc.Path)
	assert.Equal(t, []string{"invalid_request", "st-1", s.srv.URL},
		[]string{loc.Query().Get("error"), loc.Query().Get("state"), loc.Query().Get("iss")})
	assert.Equal(t, before, s.requests(t))
}

// TestAppChallengeMethod: S256 is the only method, whether the client needs
// PKCE or not; without PKCE a request may leave the challenge out.
func TestAppChallengeMethod(t *testing.T) {
	s := newLoginStand(t)
	_, challenge := pkce()
	for _, required := range []bool{true, false} {
		s.setClient(t, s.fx, s.site, required, testAppRedirect)
		s.start(t, nil)
		if !required {
			s.start(t, noPKCE)
		}
		before := s.requests(t)
		for name, extra := range map[string]url.Values{
			"plain":                {"code_challenge_method": {"plain"}},
			"no method":            {"code_challenge_method": {}},
			"method alone":         {"code_challenge": {}},
			"plain and no digest":  {"code_challenge": {}, "code_challenge_method": {"plain"}},
			"unknown method":       {"code_challenge_method": {"S512"}},
			"method in lower case": {"code_challenge_method": {"s256"}},
		} {
			code, loc := location(t, s.appURL(challenge, extra))
			assert.Equal(t, http.StatusFound, code, name)
			assert.Equal(t, testAppRedirect, loc.Scheme+"://"+loc.Host+loc.Path, name)
			assert.Equal(t, "invalid_request", loc.Query().Get("error"), "%s, PKCE required: %v", name, required)
		}
		assert.Equal(t, before, s.requests(t))
	}
}

// TestAppScopes: openid is required, email, profile and groups are kept, the
// rest is dropped, offline_access too; a resource is refused as for werbot-cli.
func TestAppScopes(t *testing.T) {
	s := newLoginStand(t)
	_, challenge := pkce()
	id := s.start(t, url.Values{"scope": {"openid offline_access groups phone mcp custom"}})
	var scopes []string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT scopes FROM oauth_auth_request WHERE id = $1", id).Scan(&scopes))
	assert.Equal(t, []string{"openid", "groups"}, scopes)

	for want, extra := range map[string]url.Values{
		"invalid_scope":  {"scope": {"email profile"}},
		"invalid_target": {"resource": {s.resource}},
	} {
		code, loc := location(t, s.appURL(challenge, extra))
		assert.Equal(t, http.StatusFound, code, want)
		assert.Equal(t, testAppRedirect, loc.Scheme+"://"+loc.Host+loc.Path, want)
		assert.Equal(t, want, loc.Query().Get("error"))
	}
}

// TestAppLoginRedirectWithoutIss: the login page's URL has only the id; the
// answer to the application has iss.
func TestAppLoginRedirectWithoutIss(t *testing.T) {
	s := newLoginStand(t)
	_, challenge := pkce()
	_, loc := location(t, s.appURL(challenge, nil))
	id, err := uuid.Parse(loc.Query().Get("id"))
	require.NoError(t, err)
	assert.Equal(t, appLoginPage+"?id="+id.String(), loc.String())

	redirect, err := s.approve(t, browserOf(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	code, loc := s.follow(t, redirect)
	assert.Equal(t, http.StatusFound, code)
	assert.Equal(t, testAppRedirect, loc.Scheme+"://"+loc.Host+loc.Path)
	assert.Equal(t, s.srv.URL, loc.Query().Get("iss"))
}

// TestAppClientOfItsOrganization: the client of one application never takes
// the redirect_uri of another organization's.
func TestAppClientOfItsOrganization(t *testing.T) {
	s := newLoginStand(t)
	_, challenge := pkce()
	other := dbtest.Seed(t, s.pool)
	const origin = "https://wiki.apps.example.test"
	s.apps.byID[other.ResourceID] = fakeApp{org: other.OrgID, app: oauth.App{Origin: origin, RedirectPath: "/"}}
	foreign := s.setClient(t, other, other.ResourceID, true)
	s.start(t, url.Values{"client_id": {foreign}, "redirect_uri": {origin + "/"}})
	s.refused(t, "foreign redirect", s.appURL(challenge, url.Values{"redirect_uri": {origin + "/"}}))
}

// TestAppDiscoveryAuthMethods: an application may send its secret as Basic
// or in the form; public clients keep none.
func TestAppDiscoveryAuthMethods(t *testing.T) {
	_, doc := getJSON(t, newStand(t).srv.URL+"/.well-known/openid-configuration")
	assert.ElementsMatch(t, []any{"client_secret_basic", "client_secret_post", "none"}, doc["token_endpoint_auth_methods_supported"])
}
