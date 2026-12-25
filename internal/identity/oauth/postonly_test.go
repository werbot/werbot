package oauth_test

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// ask makes a request whose body, if any, is a form and returns the answer.
func (s tokenStand) ask(t *testing.T, method, target, body, authz string) (status int, header http.Header, text string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, s.srv.URL+target, strings.NewReader(body))
	require.NoError(t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, res.Header, string(raw)
}

// requirePostOnly asserts a 405 that names POST and is not cached.
func requirePostOnly(t *testing.T, status int, header http.Header, msg string) {
	t.Helper()
	require.Equal(t, http.StatusMethodNotAllowed, status, msg)
	assert.Equal(t, []string{"POST"}, header.Values("Allow"), msg)
	assert.Equal(t, "no-store", header.Get("Cache-Control"), msg)
}

// TestTokenEndpointPostOnly: /oauth/token answers POST alone, whatever the
// client: another method gives no token and leaves the code and the refresh
// token usable.
func TestTokenEndpointPostOnly(t *testing.T) {
	s := newTokenStand(t)
	code, verifier, id := s.code(t, nil)
	cli, mcp := newSession(t, s.stand), s.mcpTokens(t)
	refreshOf := func(client, token string) url.Values {
		return url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {token}}
	}
	for client, form := range map[string]url.Values{
		"application": s.form(code, verifier),
		"werbot-cli":  refreshOf(oauth.ClientCLI, cli.RefreshToken),
		"URL client":  refreshOf(s.doc.clientID, mcp.RefreshToken),
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
			status, header, text := s.ask(t, method, "/oauth/token?"+form.Encode(), "", "")
			requirePostOnly(t, status, header, client+" "+method)
			assert.False(t, strings.Contains(text, "token\""), "%s %s: a token in the answer", client, method)
			status, header, _ = s.ask(t, method, "/oauth/token", form.Encode(), "")
			requirePostOnly(t, status, header, client+" "+method+" with a body")
		}
	}
	assert.Equal(t, "code", s.state(t, id))
	assert.Equal(t, http.StatusOK, s.post(t, s.form(code, verifier)).Status, "POST: application")
	assert.Equal(t, http.StatusOK, s.post(t, refreshOf(oauth.ClientCLI, cli.RefreshToken)).Status, "POST: werbot-cli")
	assert.Equal(t, http.StatusOK, s.post(t, refreshOf(s.doc.clientID, mcp.RefreshToken)).Status, "POST: URL client")
}

// TestCredentialEndpointsPostOnly: the other endpoints a client brings a
// secret or a token to answer POST alone too.
func TestCredentialEndpointsPostOnly(t *testing.T) {
	s := newTokenStand(t)
	cli := newSession(t, s.stand)
	for path, form := range map[string]url.Values{
		"/oauth/revoke":               {"client_id": {oauth.ClientCLI}, "token": {cli.RefreshToken}},
		"/oauth/introspect":           {"token": {cli.AccessToken}},
		"/oauth/device_authorization": {"client_id": {oauth.ClientCLI}, "scope": {"openid offline_access"}},
	} {
		authz := ""
		if path == "/oauth/introspect" {
			authz = basic(s.client, s.secret)
		}
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			status, header, _ := s.ask(t, method, path+"?"+form.Encode(), "", authz)
			requirePostOnly(t, status, header, method+" "+path)
		}
		if path == "/oauth/revoke" {
			reason, _ := session(t, s.stand)
			assert.Empty(t, reason, "the session is live")
		}
		status, _, _ := s.ask(t, http.MethodPost, path, form.Encode(), authz)
		assert.Equal(t, http.StatusOK, status, "POST "+path)
	}
	for _, path := range []string{"/oauth/authorize", "/oauth/userinfo", "/oauth/keys", "/.well-known/openid-configuration"} {
		status, _, _ := s.ask(t, http.MethodGet, path, "", "")
		assert.NotEqual(t, http.StatusMethodNotAllowed, status, "GET "+path)
	}
}

// TestPostOnlyBeforeForm: the method is refused before the form is read.
func TestPostOnlyBeforeForm(t *testing.T) {
	s := newTokenStand(t)
	const malformed = "%zz"
	large := "a=" + strings.Repeat("a", 64<<10)
	for body, want := range map[string]int{malformed: http.StatusBadRequest, large: http.StatusRequestEntityTooLarge} {
		status, _, _ := s.ask(t, http.MethodPost, "/oauth/token", body, "")
		require.Equal(t, want, status, "positive control")
		status, header, _ := s.ask(t, http.MethodPut, "/oauth/token", body, "")
		requirePostOnly(t, status, header, "PUT")
	}
	status, header, _ := s.ask(t, http.MethodGet, "/oauth/token?"+malformed, "", "")
	requirePostOnly(t, status, header, "GET")
}

// TestTokenAnswersNoStore: no answer of /oauth/token may be cached
// (RFC 6749 §5.1), whoever gives it.
func TestTokenAnswersNoStore(t *testing.T) {
	s := newTokenStand(t)
	code, verifier, _ := s.code(t, nil)
	good, bad := s.form(code, verifier).Encode(), s.form(code, verifier)
	bad.Del("client_secret")
	answers := func(msg, body string, want int) {
		t.Helper()
		status, header, _ := s.ask(t, http.MethodPost, "/oauth/token", body, "")
		require.Equal(t, want, status, msg)
		assert.Equal(t, []string{"no-store"}, header.Values("Cache-Control"), msg)
	}
	answers("no secret", bad.Encode(), http.StatusUnauthorized)
	answers("tokens", good, http.StatusOK)
	answers("used code", good, http.StatusBadRequest)
	answers("malformed form", "%zz", http.StatusBadRequest)
	answers("large form", "a="+strings.Repeat("a", 64<<10), http.StatusRequestEntityTooLarge)
	answers("claims that are no object", url.Values{"subject_token": {"e30.W10.x"}}.Encode(), http.StatusBadRequest)
	_, err := dbtest.OwnerPool(t, s.app).Exec(t.Context(), "DROP TABLE rate_limit")
	require.NoError(t, err)
	answers("no rate store", good, http.StatusInternalServerError)
}
