package mcptest_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
)

const callback = "https://app.werbot.test/api/mcp-upstream/callback"

// authorize sends an authorization request of clientID with redirectURI
// and returns the status and Location of the answer, never following a
// redirect.
func authorize(t *testing.T, a *mcptest.AuthServer, clientID, redirectURI string) (int, string) {
	t.Helper()
	c := *a.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	q := url.Values{"response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {"x"},
		"client_id": {clientID}, "redirect_uri": {redirectURI}, "state": {"st"}}
	res, err := c.Get(a.URL + "/authorize?" + q.Encode())
	require.NoError(t, err)
	_ = res.Body.Close()
	return res.StatusCode, res.Header.Get("Location")
}

// register registers a client with redirectURIs and returns its client_id.
func register(t *testing.T, a *mcptest.AuthServer, redirectURIs ...string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"redirect_uris": redirectURIs})
	require.NoError(t, err)
	res, err := a.Client().Post(a.URL+"/register", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusCreated, res.StatusCode)
	var out struct {
		ClientID     string   `json:"client_id"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&out))
	assert.Equal(t, redirectURIs, out.RedirectURIs)
	return out.ClientID
}

// TestAuthorizeRedirectsOnlyToRegisteredURIs: /authorize redirects only to
// a redirect URI registered for the client (RFC 6749 §3.1.2.3), never to
// any other one.
func TestAuthorizeRedirectsOnlyToRegisteredURIs(t *testing.T) {
	a := mcptest.NewAuthServer(t)
	a.Set(func(c *mcptest.AuthConfig) { c.DCR, c.RedirectURIs = true, []string{callback} })
	dcr := register(t, a, "https://dcr.example/cb")

	for _, tc := range []struct{ name, client, uri string }{
		{"pre-registered client", "werbot-app", callback},
		{"registered dynamically", dcr, "https://dcr.example/cb"},
	} {
		status, back := authorize(t, a, tc.client, tc.uri)
		require.Equal(t, http.StatusFound, status, tc.name)
		loc, err := url.Parse(back)
		require.NoError(t, err)
		assert.Equal(t, tc.uri, loc.Scheme+"://"+loc.Host+loc.Path, tc.name)
		assert.Equal(t, "st", loc.Query().Get("state"), tc.name)
		assert.NotEmpty(t, loc.Query().Get("code"), tc.name)
	}

	for _, tc := range []struct{ name, client, uri string }{
		{"unregistered", "werbot-app", "https://evil.example/cb"},
		{"another client's", "werbot-app", "https://dcr.example/cb"},
		{"not the dynamic client's", dcr, callback},
		{"a registered one extended", "werbot-app", callback + "/../../evil"},
	} {
		status, back := authorize(t, a, tc.client, tc.uri)
		assert.Equal(t, http.StatusBadRequest, status, tc.name)
		assert.Empty(t, back, tc.name)
	}
}
