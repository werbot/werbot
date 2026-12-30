package oauth_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const cimdRedirect = "http://127.0.0.1:5555/cb"

// authorizeURL is a CIMD authorization request: client_id URL, a loopback
// redirect of the document, scope mcp, the resource and S256; extra
// overrides (an empty slice deletes a parameter).
func (s cimdStand) authorizeURL(challenge string, extra url.Values) string {
	q := url.Values{
		"client_id": {s.doc.clientID}, "response_type": {"code"}, "scope": {"mcp"}, "redirect_uri": {cimdRedirect},
		"state": {"st-1"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "resource": {s.resource},
	}
	for k, v := range extra {
		if len(v) == 0 {
			delete(q, k)
			continue
		}
		q[k] = v
	}
	return s.srv.URL + "/oauth/authorize?" + q.Encode()
}

// authorize starts a CIMD request and returns its id from the consent URL.
func (s cimdStand) authorize(t *testing.T, challenge string) uuid.UUID {
	t.Helper()
	code, loc := location(t, s.authorizeURL(challenge, nil))
	require.Equal(t, http.StatusFound, code)
	require.Equal(t, testWebURL+"/cli/authorize", loc.Scheme+"://"+loc.Host+loc.Path)
	id, err := uuid.Parse(loc.Query().Get("id"))
	require.NoError(t, err)
	return id
}

// login runs a CIMD authorize, the member's consent and the callback: code and verifier.
func (s cimdStand) login(t *testing.T) (code, verifier string) {
	t.Helper()
	verifier, challenge := pkce()
	id := s.authorize(t, challenge)
	redirect, err := s.p.ApproveAuthRequest(context.Background(), cookieAs(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	loc := callback(t, s.srv, redirect)
	require.Empty(t, loc.Query().Get("error"))
	return loc.Query().Get("code"), verifier
}

// token posts a token request of the CIMD client.
func (s cimdStand) token(t *testing.T, form url.Values) tokenResponse {
	t.Helper()
	form.Set("client_id", s.doc.clientID)
	res, err := http.PostForm(s.srv.URL+"/oauth/token", form)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	tr := tokenResponse{Status: res.StatusCode}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&tr))
	return tr
}

func codeForm(code, verifier string, resource ...string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
		"redirect_uri": {cimdRedirect}, "resource": resource,
	}
}

func TestAuthorizeCIMD(t *testing.T) {
	s := newCIMDStand(t)
	_, challenge := pkce()
	id := s.authorize(t, challenge)
	var clientID, kind string
	var resource *string
	var scopes []string
	require.NoError(t, s.pool.QueryRow(context.Background(),
		"SELECT client_id, client_kind, resource, scopes FROM oauth_auth_request WHERE id = $1", id).
		Scan(&clientID, &kind, &resource, &scopes))
	assert.Equal(t, s.doc.clientID, clientID)
	assert.Equal(t, "cimd", kind)
	require.NotNil(t, resource)
	assert.Equal(t, s.resource, *resource)
	assert.ElementsMatch(t, []string{"mcp", "offline_access"}, scopes)
	assert.EqualValues(t, 1, s.doc.hits.Load())

	// The https redirect of the document and openid are accepted too.
	code, loc := location(t, s.authorizeURL(challenge, url.Values{"redirect_uri": {"https://app.example/cb"}, "scope": {"openid mcp offline_access"}}))
	assert.Equal(t, http.StatusFound, code)
	assert.Equal(t, testWebURL+"/cli/authorize", loc.Scheme+"://"+loc.Host+loc.Path)
}

// TestAuthorizeCIMDRejects: errors after the redirect is known go to it.
func TestAuthorizeCIMDRejects(t *testing.T) {
	s := newCIMDStand(t)
	_, challenge := pkce()
	for name, c := range map[string]struct {
		extra url.Values
		want  string
	}{
		"no resource":        {url.Values{"resource": {}}, "invalid_target"},
		"foreign resource":   {url.Values{"resource": {"https://other/mcp"}}, "invalid_target"},
		"two resources":      {url.Values{"resource": {s.resource, s.resource}}, "invalid_target"},
		"resource with path": {url.Values{"resource": {s.resource + "/x"}}, "invalid_target"},
		"no mcp scope":       {url.Values{"scope": {"openid"}}, "invalid_scope"},
		"extra scope":        {url.Values{"scope": {"mcp profile"}}, "invalid_scope"},
		"plain PKCE":         {url.Values{"code_challenge_method": {"plain"}}, "invalid_request"},
		"no PKCE":            {url.Values{"code_challenge": {}, "code_challenge_method": {}}, "invalid_request"},
	} {
		code, loc := location(t, s.authorizeURL(challenge, c.extra))
		assert.Equal(t, http.StatusFound, code, name)
		assert.Equal(t, cimdRedirect, loc.Scheme+"://"+loc.Host+loc.Path, name)
		assert.Equal(t, c.want, loc.Query().Get("error"), name)
	}

	// werbot-cli never gets scope mcp or a resource.
	for name, extra := range map[string]url.Values{
		"cli scope mcp": {"scope": {"openid offline_access mcp"}},
		"cli resource":  {"resource": {s.resource}},
	} {
		code, loc := location(t, authorizeURL(s.srv, testRedirect, challenge, extra))
		assert.Equal(t, http.StatusFound, code, name)
		assert.Equal(t, testRedirect, loc.Scheme+"://"+loc.Host+loc.Path, name)
		want := map[string]string{"cli scope mcp": "invalid_scope", "cli resource": "invalid_target"}[name]
		assert.Equal(t, want, loc.Query().Get("error"), name)
	}
}

// TestAuthorizeCIMDPrecheck: a redirect outside the document, a repeated
// client_id or redirect_uri, or a document that cannot be fetched is a 400
// page: no Location at all.
func TestAuthorizeCIMDPrecheck(t *testing.T) {
	s := newCIMDStand(t)
	_, challenge := pkce()
	for name, extra := range map[string]url.Values{
		"foreign https":       {"redirect_uri": {"https://evil.example/cb"}},
		"https other path":    {"redirect_uri": {"https://app.example/cb2"}},
		"https with port":     {"redirect_uri": {"https://app.example:444/cb"}},
		"https with query":    {"redirect_uri": {"https://app.example/cb?x=1"}},
		"loopback other host": {"redirect_uri": {"http://localhost:5555/cb"}},
		"loopback other path": {"redirect_uri": {"http://127.0.0.1:5555/other"}},
		"loopback https":      {"redirect_uri": {"https://127.0.0.1:5555/cb"}},
		"loopback fragment":   {"redirect_uri": {cimdRedirect + "#f"}},
		"loopback userinfo":   {"redirect_uri": {"http://u@127.0.0.1:5555/cb"}},
		"two redirects":       {"redirect_uri": {cimdRedirect, "https://evil.example/cb"}},
		"two client ids":      {"client_id": {s.doc.clientID, s.doc.clientID}},
		"no redirect":         {"redirect_uri": {}},
		"bad client id":       {"client_id": {"https://client.example/"}},
		"unknown client":      {"client_id": {"x"}},
	} {
		code, loc := location(t, s.authorizeURL(challenge, extra))
		assert.Equal(t, http.StatusBadRequest, code, name)
		assert.Empty(t, loc.String(), name)
	}

	s.doc.answer(http.StatusNotFound, nil)
	_, err := s.pool.Exec(context.Background(), "DELETE FROM oauth_client_metadata")
	require.NoError(t, err)
	code, loc := location(t, s.authorizeURL(challenge, nil))
	assert.Equal(t, http.StatusBadRequest, code, "document not fetched")
	assert.Empty(t, loc.String())
}

// TestCIMDCallbackWithoutFetch: once the request exists, the callback and
// the code exchange never fetch the document: they work after it is gone.
func TestCIMDCallbackWithoutFetch(t *testing.T) {
	s := newCIMDStand(t)
	verifier, challenge := pkce()
	id := s.authorize(t, challenge)
	s.doc.answer(http.StatusInternalServerError, nil)
	_, err := s.pool.Exec(context.Background(), "DELETE FROM oauth_client_metadata")
	require.NoError(t, err)
	redirect, err := s.p.ApproveAuthRequest(context.Background(), cookieAs(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	loc := callback(t, s.srv, redirect)
	assert.Equal(t, cimdRedirect, loc.Scheme+"://"+loc.Host+loc.Path)
	require.NotEmpty(t, loc.Query().Get("code"))
	assert.EqualValues(t, 1, s.doc.hits.Load(), "callback fetched the document")

	tr := s.token(t, codeForm(loc.Query().Get("code"), verifier, s.resource))
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	assert.NotEmpty(t, tr.RefreshToken)
	assert.EqualValues(t, 1, s.doc.hits.Load(), "token endpoint fetched the document")
}

// TestCIMDTokenWithoutDocument: the refresh of a URL client needs no document either.
func TestCIMDTokenWithoutDocument(t *testing.T) {
	s := newCIMDStand(t)
	code, verifier := s.login(t)
	tr := s.token(t, codeForm(code, verifier, s.resource))
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	s.doc.answer(http.StatusInternalServerError, nil)
	_, err := s.pool.Exec(context.Background(), "DELETE FROM oauth_client_metadata")
	require.NoError(t, err)
	r := s.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tr.RefreshToken}})
	require.Equal(t, http.StatusOK, r.Status, r.Error)
	assert.EqualValues(t, 1, s.doc.hits.Load())

	_, challenge := pkce()
	status, loc := location(t, s.authorizeURL(challenge, nil))
	assert.Equal(t, http.StatusBadRequest, status, "a new authorize needs the document")
	assert.Empty(t, loc.String())
}

// TestCIMDClientGrants: a URL client has the code and refresh grants only.
func TestCIMDClientGrants(t *testing.T) {
	s := newCIMDStand(t)
	var dr deviceResponse
	status := postJSON(t, s.srv.URL+"/oauth/device_authorization", url.Values{
		"client_id": {s.doc.clientID}, "scope": {"openid offline_access"},
	}, &dr)
	assert.NotEqual(t, http.StatusOK, status)
	assert.Empty(t, dr.DeviceCode)

	tr := s.token(t, url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {"x"},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
	})
	assert.NotEqual(t, http.StatusOK, tr.Status)
	assert.Empty(t, tr.AccessToken)
}

// TestURLClientNeedsMCP: without MCPResource and Clients a client_id URL is
// an unknown client on every endpoint.
func TestURLClientNeedsMCP(t *testing.T) {
	s := newStand(t)
	var dr deviceResponse
	postJSON(t, s.srv.URL+"/oauth/device_authorization", url.Values{"client_id": {testClientID}, "scope": {"openid offline_access"}}, &dr)
	assert.Equal(t, "invalid_client", dr.Error)
	var tr tokenResponse
	postJSON(t, s.srv.URL+"/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {testClientID}, "refresh_token": {"x"}}, &tr)
	assert.Equal(t, "invalid_client", tr.Error)
}

// TestCIMDFetchRateLimit: past CIMDFetchPerIP document fetches a minute
// from one client IP, a cache miss is refused (429) without a fetch.
func TestCIMDFetchRateLimit(t *testing.T) {
	s := newCIMDStand(t)
	dbtest.OneRateWindow(t, s.app)
	_, challenge := pkce()
	for i := range oauth.CIMDFetchPerIP {
		code, _ := location(t, s.authorizeURL(challenge, url.Values{"client_id": {fmt.Sprintf("%s/c%d.json", s.doc.URL, i)}}))
		require.Equal(t, http.StatusBadRequest, code, "document of another client_id: refused after its fetch")
	}
	require.EqualValues(t, oauth.CIMDFetchPerIP, s.doc.hits.Load())
	res, err := noRedirect.Get(s.authorizeURL(challenge, nil))
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusTooManyRequests, res.StatusCode)
	assert.Equal(t, "60", res.Header.Get("Retry-After"))
	assert.Empty(t, res.Header.Get("Location"))
	assert.EqualValues(t, oauth.CIMDFetchPerIP, s.doc.hits.Load(), "fetched over the limit")
}
