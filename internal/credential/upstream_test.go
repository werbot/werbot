package credential_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

func TestClientMetadataDocument(t *testing.T) {
	e := upSetup(t)
	w := httptest.NewRecorder()
	e.up.ClientMetadataHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, publicURL+"/oauth/mcp-client", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.Equal(t, "public, max-age=3600", w.Header().Get("Cache-Control"))
	var doc map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &doc))
	assert.Equal(t, map[string]any{"client_id": publicURL + "/oauth/mcp-client", "client_name": "Werbot", "client_uri": webURL,
		"redirect_uris": []any{webURL + "/api/mcp-upstream/callback"}, "grant_types": []any{"authorization_code", "refresh_token"},
		"response_types": []any{"code"}, "token_endpoint_auth_method": "none"}, doc)
}

// connectURL runs Connect and parses the authorize URL.
func connectURL(t *testing.T, e *upEnv) url.Values {
	t.Helper()
	u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.NoError(t, err)
	p, err := url.Parse(u)
	require.NoError(t, err)
	assert.Equal(t, e.as.URL+"/authorize", p.Scheme+"://"+p.Host+p.Path)
	return p.Query()
}

func TestConnectCIMD(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD, c.DCR = true, true })
	q := connectURL(t, e)
	assert.Equal(t, publicURL+"/oauth/mcp-client", q.Get("client_id"))
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.Len(t, q.Get("code_challenge"), 43)
	assert.Equal(t, e.as.ResourceURL(), q.Get("resource"))
	assert.Equal(t, "read write", q.Get("scope"))
	assert.Equal(t, webURL+"/api/mcp-upstream/callback", q.Get("redirect_uri"))
	if strings.Contains(q.Get("state"), e.user.UserID.String()) || strings.Contains(q.Get("state"), e.org.String()) {
		t.Fatal("the state carries an id in clear text")
	}
	assert.Zero(t, e.as.Paths()["/register"], "a client metadata document needs no registration")

	// Without resource metadata the origin is the authorization server and
	// the scope falls back to the resource metadata's (none here).
	e.as.Set(func(c *mcptest.AuthConfig) { c.PRM = false })
	q = connectURL(t, e)
	assert.Equal(t, publicURL+"/oauth/mcp-client", q.Get("client_id"))

	// Without oauth_scopes the scopes of the resource metadata are asked.
	e.as.Set(func(c *mcptest.AuthConfig) { c.PRM, c.Scopes = true, []string{"files:read"} })
	r := e.res[e.jira]
	r.Scopes = nil
	e.res[e.jira] = r
	assert.Equal(t, "files:read", connectURL(t, e).Get("scope"))
}

func TestConnectPreregistered(t *testing.T) {
	for _, tc := range []struct {
		methods []string
		basic   bool
	}{{nil, true}, {[]string{"client_secret_basic", "client_secret_post"}, true}, {[]string{"client_secret_post"}, false}} {
		e := upSetup(t)
		e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD, c.AuthMethods = true, tc.methods })
		r := e.res[e.jira]
		r.ClientID = "werbot-app"
		e.res[e.jira] = r
		require.NoError(t, e.svc.Set(e.ctx(e.user), e.org, e.jira, credential.SlotPrimary, connector.CredentialOAuthClientSecret, []byte("s3cret-value")))
		assert.Equal(t, "werbot-app", connectURL(t, e).Get("client_id"))

		e.connect(t)
		tok := e.tokenRequests()
		require.Len(t, tok, 1)
		if tc.basic {
			req := http.Request{Header: http.Header{"Authorization": {tok[0].Authorization}}}
			id, sec, ok := req.BasicAuth()
			assert.True(t, ok && id == "werbot-app" && sec == "s3cret-value", "Basic with the client secret")
			assert.Empty(t, tok[0].Form.Get("client_secret"))
		} else {
			assert.Empty(t, tok[0].Authorization)
			assert.Equal(t, "s3cret-value", tok[0].Form.Get("client_secret"))
		}
		assert.Equal(t, "werbot-app", tok[0].Form.Get("client_id"))
	}
}

func TestConnectDCR(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.DCR = true })
	q := connectURL(t, e)
	assert.True(t, strings.HasPrefix(q.Get("client_id"), "dcr-"), q.Get("client_id"))
	var regs []map[string]any
	for _, r := range e.as.Requests() {
		if r.Path == "/register" {
			var m map[string]any
			require.NoError(t, json.Unmarshal(r.Body, &m))
			regs = append(regs, m)
		}
	}
	require.Len(t, regs, 1)
	assert.Equal(t, []any{webURL + "/api/mcp-upstream/callback"}, regs[0]["redirect_uris"])
	assert.Equal(t, "none", regs[0]["token_endpoint_auth_method"])

	e.as.Set(func(c *mcptest.AuthConfig) { c.DCRSecret = true })
	_, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "upstream requires a confidential client; set oauth_client_id and oauth_client_secret")
}

func TestRegisterErrorNotEchoed(t *testing.T) {
	logs := captureLogs(t)
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.DCR, c.DCRStatus = true, http.StatusInternalServerError })
	_, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "upstream client registration failed: 500")
	if strings.Contains(err.Error(), mcptest.BodyMarker) || strings.Contains(logs.String(), mcptest.BodyMarker) {
		t.Fatal("the registration response body is passed on")
	}
}

func TestConnectNoRegistration(t *testing.T) {
	e := upSetup(t)
	_, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "upstream authorization server supports neither client metadata documents nor dynamic registration; set oauth_client_id")

	// A client metadata document is only offered from an https public URL.
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	_, err = e.upstream("http://werbot.test", e.as.Client()).Connect(e.ctx(e.user), e.user, e.jira)
	assert.ErrorContains(t, err, "supports neither client metadata documents nor dynamic registration")
}

func TestConnectRequiresS256(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD, c.Methods = true, []string{"plain"} })
	_, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "upstream authorization server does not support PKCE S256")
}

func TestConnectNoASMetadata(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD, c.NoMetadata = true, true })
	u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "upstream authorization server metadata not found")
	assert.Empty(t, u)
}

func TestConnectPRMResourceMismatch(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD, c.PRMResource = true, "https://other.example/mcp" })
	_, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "upstream resource metadata")
	assert.Zero(t, e.as.Paths()["/.well-known/oauth-authorization-server"], "no authorization server is asked")
}

func TestConnectChecks(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	r := e.res[e.jira]
	r.AuthMode = "headers"
	e.res[e.jira] = r
	_, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "resource does not use oauth")

	hidden := credential.NewUpstream(e.svc, e.res, fakeAccessible(nil), credential.UpstreamConfig{PublicURL: publicURL, WebURL: webURL, HTTPClient: e.as.Client()})
	_, err = hidden.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Empty(t, e.as.Requests(), "nothing is fetched for a refused resource")
}

func TestDiscoveryBlocksSpecialAddresses(t *testing.T) {
	logs := captureLogs(t)
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	_, err := e.upstream(publicURL, nil).Connect(e.ctx(e.user), e.user, e.jira) // the production client
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, "failed precondition: upstream resource metadata failed: 0", "a fixed text without the address")
	assert.Contains(t, logs.String(), "is not allowed", "the refused dial is logged")
	assert.Empty(t, e.as.Requests(), "no request reaches a loopback address")

	e.as.Set(func(c *mcptest.AuthConfig) { c.Redirect = true })
	_, err = e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Zero(t, e.as.Paths()["/copy/.well-known/oauth-authorization-server"], "a redirect is never followed")

	e.as.Set(func(c *mcptest.AuthConfig) { c.Redirect, c.CIMD, c.DCR, c.RegRedirect = false, false, true, true })
	_, err = e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "upstream client registration failed: 307")
	assert.Zero(t, e.as.Paths()["/copy/register"], "a redirect is never followed")
}

func TestListConnectionsAndDisconnect(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	wiki := addResource(t, e, "wiki", "oauth")
	addResource(t, e, "files", "headers")
	acc := keys(e.res)
	addResource(t, e, "secret", "oauth") // not accessible
	up := credential.NewUpstream(e.svc, e.res, fakeAccessible(acc), credential.UpstreamConfig{PublicURL: publicURL, WebURL: webURL, HTTPClient: e.as.Client()})

	cs, err := up.ListConnections(e.ctx(e.user), e.user)
	require.NoError(t, err)
	require.Len(t, cs, 2)
	assert.Equal(t, e.jira, cs[0].ResourceID)
	assert.True(t, cs[0].Connected)
	require.NotNil(t, cs[0].ExpiresAt)
	assert.Equal(t, []string{"read", "write"}, cs[0].Scopes)
	assert.Equal(t, credential.Connection{ResourceID: wiki, ResourceName: "wiki"}, cs[1])

	others, err := up.ListConnections(e.ctx(e.other), e.other)
	require.NoError(t, err)
	assert.False(t, others[0].Connected, "connections are per member")

	require.NoError(t, up.Disconnect(e.ctx(e.user), e.user, e.jira))
	assert.Zero(t, e.rows(t))
	var n int
	require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_event WHERE action = 'mcp_upstream.disconnect'
		AND actor_kind = 'user' AND actor_user_id = $1 AND data->>'resource_id' = $2`, e.user.UserID, e.jira.String()).Scan(&n))
	assert.Equal(t, 1, n)
	require.NoError(t, up.Disconnect(e.ctx(e.user), e.user, e.jira), "nothing to delete is not an error")
}

// addResource adds a resource of auth mode mode to the database and to e.res.
func addResource(t *testing.T, e *upEnv, name, mode string) uuid.UUID {
	t.Helper()
	r := e.res[e.jira]
	r.ID, r.Name, r.AuthMode = dbtest.Resource(t, e.pool, e.org, name, nil), name, mode
	e.res[r.ID] = r
	return r.ID
}

// TestUpstreamBodyCap: an upstream answer is read up to 64 KiB only.
func TestUpstreamBodyCap(t *testing.T) {
	e := upSetup(t)
	big := make([]string, 70<<10/16)
	for i := range big {
		big[i] = "scope:0123456789"
	}
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD, c.Scopes = true, big })
	_, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "upstream resource metadata")
}
