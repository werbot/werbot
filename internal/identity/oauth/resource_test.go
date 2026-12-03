package oauth_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
)

func requireInvalidTarget(t *testing.T, tr tokenResponse, msg string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, tr.Status, msg)
	require.Equal(t, "invalid_target", tr.Error, msg)
	require.Empty(t, tr.AccessToken, msg)
}

// TestTokenResourceMismatch: the code exchange of a URL client names the
// stored resource exactly once; its refresh may omit it but never names
// another; werbot-cli never sends one.
func TestTokenResourceMismatch(t *testing.T) {
	s := newCIMDStand(t)
	code, verifier := s.login(t)
	requireInvalidTarget(t, s.token(t, codeForm(code, verifier)), "no resource")
	requireInvalidTarget(t, s.token(t, codeForm(code, verifier, "https://other/mcp")), "foreign resource")
	requireInvalidTarget(t, s.token(t, codeForm(code, verifier, s.resource, s.resource)), "two resources")
	tr := s.token(t, codeForm(code, verifier, s.resource))
	require.Equal(t, http.StatusOK, tr.Status, "the refused attempts did not use the code: %s", tr.Error)

	refresh := func(resource ...string) tokenResponse {
		return s.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tr.RefreshToken}, "resource": resource})
	}
	requireInvalidTarget(t, refresh("https://other/mcp"), "refresh: foreign resource")
	r := refresh(s.resource)
	require.Equal(t, http.StatusOK, r.Status, r.Error)
	tr = r
	r = refresh()
	require.Equal(t, http.StatusOK, r.Status, r.Error)

	// werbot-cli: no resource on the code exchange or the refresh.
	cliCode, cliVerifier := login(t, s.stand, s.fx.MemberID)
	res, err := http.PostForm(s.srv.URL+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {oauth.ClientCLI}, "code": {cliCode},
		"code_verifier": {cliVerifier}, "redirect_uri": {testRedirect}, "resource": {s.resource},
	})
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
	cli := exchangeCode(t, s.srv, cliCode, cliVerifier, testRedirect)
	require.Equal(t, http.StatusOK, cli.Status, cli.Error)
	res, err = http.PostForm(s.srv.URL+"/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "client_id": {oauth.ClientCLI}, "refresh_token": {cli.RefreshToken}, "resource": {s.resource},
	})
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
}

// issOnce asserts iss=issuer appears exactly once in the query of loc.
func issOnce(t *testing.T, loc *url.URL, issuer, msg string) {
	t.Helper()
	assert.Equal(t, []string{issuer}, loc.Query()["iss"], msg)
}

// TestAuthorizationResponseIss: the callback's redirect carries iss once,
// on success and on a denial, for werbot-cli and URL clients.
func TestAuthorizationResponseIss(t *testing.T) {
	s := newCIMDStand(t)
	ctx := context.Background()
	_, challenge := pkce()
	id := authorize(t, s.srv, challenge, nil)
	redirect, err := s.p.ApproveAuthRequest(ctx, cookieAs(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	loc := callback(t, s.srv, redirect)
	assert.Equal(t, testRedirect, loc.Scheme+"://"+loc.Host+loc.Path)
	assert.NotEmpty(t, loc.Query().Get("code"))
	assert.Equal(t, "st-1", loc.Query().Get("state"))
	issOnce(t, loc, s.srv.URL, "cli code")

	id = authorize(t, s.srv, challenge, nil)
	redirect, err = s.p.DenyAuthRequest(ctx, cookieAs(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	loc = callback(t, s.srv, redirect)
	assert.Equal(t, "interaction_required", loc.Query().Get("error"))
	issOnce(t, loc, s.srv.URL, "cli deny")

	id = s.authorize(t, challenge)
	redirect, err = s.p.ApproveAuthRequest(ctx, cookieAs(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	loc = callback(t, s.srv, redirect)
	assert.Equal(t, cimdRedirect, loc.Scheme+"://"+loc.Host+loc.Path)
	assert.NotEmpty(t, loc.Query().Get("code"))
	issOnce(t, loc, s.srv.URL, "cimd code")
}

// TestAuthorizeErrorHasIss: an error redirect of /oauth/authorize carries
// iss once, the consent redirect none; a response mode other than query
// (whose error would bypass iss) is a 400 page.
func TestAuthorizeErrorHasIss(t *testing.T) {
	s := newCIMDStand(t)
	_, challenge := pkce()
	code, loc := location(t, authorizeURL(s.srv, testRedirect, challenge, url.Values{"code_challenge_method": {"plain"}}))
	require.Equal(t, http.StatusFound, code)
	assert.Equal(t, "invalid_request", loc.Query().Get("error"))
	issOnce(t, loc, s.srv.URL, "cli error")

	code, loc = location(t, s.authorizeURL(challenge, url.Values{"resource": {}}))
	require.Equal(t, http.StatusFound, code)
	assert.Equal(t, "invalid_target", loc.Query().Get("error"))
	issOnce(t, loc, s.srv.URL, "cimd error")

	_, loc = location(t, authorizeURL(s.srv, testRedirect, challenge, nil))
	assert.Empty(t, loc.Query()["iss"], "consent redirect")

	for name, extra := range map[string]url.Values{
		"fragment": {"response_mode": {"fragment"}}, "form_post": {"response_mode": {"form_post"}},
		"query.jwt": {"response_mode": {"query.jwt"}}, "two modes": {"response_mode": {"query", "query"}},
		"id_token": {"response_type": {"id_token"}}, "id_token token": {"response_type": {"id_token token"}},
		"code id_token": {"response_type": {"code id_token"}}, "no response_type": {"response_type": {""}},
		"two response_types": {"response_type": {"code", "code"}},
	} {
		extra.Set("code_challenge_method", "plain")
		code, loc = location(t, authorizeURL(s.srv, testRedirect, challenge, extra))
		assert.Equal(t, http.StatusBadRequest, code, name)
		assert.Empty(t, loc.String(), name)
	}
	code, _ = location(t, authorizeURL(s.srv, testRedirect, challenge, url.Values{"response_mode": {"query"}}))
	assert.Equal(t, http.StatusFound, code)
}

// TestASMetadataMCP: both well-known documents are the op document plus
// CIMD, RFC 9207 iss and the mcp scope; no dynamic registration.
func TestASMetadataMCP(t *testing.T) {
	s := newCIMDStand(t)
	oidcBody, doc := getJSON(t, s.srv.URL+"/.well-known/openid-configuration")
	asBody, _ := getJSON(t, s.srv.URL+"/.well-known/oauth-authorization-server")
	assert.JSONEq(t, string(oidcBody), string(asBody))
	assert.Equal(t, true, doc["client_id_metadata_document_supported"])
	assert.Equal(t, true, doc["authorization_response_iss_parameter_supported"])
	assert.Equal(t, []any{"S256"}, doc["code_challenge_methods_supported"])
	assert.Contains(t, doc["scopes_supported"], "mcp")
	assert.Contains(t, doc["scopes_supported"], "offline_access")
	assert.NotContains(t, doc, "registration_endpoint")
	assert.Equal(t, s.srv.URL, doc["issuer"])
	assert.Equal(t, s.srv.URL+"/oauth/token", doc["token_endpoint"])

	res, err := http.Post(s.srv.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["https://x/cb"]}`))
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusNotFound, res.StatusCode)
}

// TestASMetadataMergedOnce: without MCP the documents keep iss support but
// advertise neither CIMD nor mcp; both paths serve one body.
func TestASMetadataMergedOnce(t *testing.T) {
	srv := newStand(t).srv
	oidcBody, doc := getJSON(t, srv.URL+"/.well-known/openid-configuration")
	asBody, _ := getJSON(t, srv.URL+"/.well-known/oauth-authorization-server")
	assert.JSONEq(t, string(oidcBody), string(asBody))
	assert.Equal(t, true, doc["authorization_response_iss_parameter_supported"])
	assert.NotContains(t, doc, "client_id_metadata_document_supported")
	assert.NotContains(t, doc["scopes_supported"], "mcp")

	res, err := http.Get(srv.URL + "/.well-known/oauth-authorization-server")
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, "application/json", res.Header.Get("Content-Type"))

	// No method reaches op's own, unmerged document.
	for _, path := range []string{"/.well-known/openid-configuration", "/.well-known/oauth-authorization-server"} {
		res, err := http.Post(srv.URL+path, "application/json", nil)
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		require.NoError(t, err)
		assert.JSONEq(t, string(oidcBody), string(body), path)
	}
}
