package credential_test

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

func TestCallbackStoresTokens(t *testing.T) {
	logs := captureLogs(t)
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.NoError(t, err)
	w := e.callback(&e.user, e.authorize(t, u))
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
	assert.Equal(t, webURL+"/?mcp_connected=jira", w.Header().Get("Location"))

	var (
		access, refresh       []byte
		keyID, client, issuer string
		scopes                []string
		ttl                   float64
	)
	require.NoError(t, e.sys.QueryRow(context.Background(), `SELECT access_ciphertext, refresh_ciphertext, key_id, client_id, issuer, scopes,
		extract(epoch FROM expires_at - now()) FROM mcp_upstream_token WHERE user_id = $1 AND resource_id = $2 AND org_id = $3`,
		e.user.UserID, e.jira, e.org).Scan(&access, &refresh, &keyID, &client, &issuer, &scopes, &ttl))
	noTokens(t, string(access)+string(refresh), "the stored ciphertext")
	assert.True(t, strings.HasPrefix(keyID, orgkey.KeyIDPrefix), "sealed with the key of the organization, not %q", keyID)
	assert.Equal(t, publicURL+"/oauth/mcp-client", client)
	assert.Equal(t, e.as.URL, issuer)
	assert.Equal(t, []string{"read", "write"}, scopes)
	assert.InDelta(t, 3600, ttl, 60)

	tok := e.tokenRequests()
	require.Len(t, tok, 1)
	assert.Equal(t, "authorization_code", tok[0].Form.Get("grant_type"))
	assert.Len(t, tok[0].Form.Get("code_verifier"), 43)
	assert.Equal(t, e.as.ResourceURL(), tok[0].Form.Get("resource"))
	assert.Equal(t, webURL+"/api/mcp-upstream/callback", tok[0].Form.Get("redirect_uri"))
	assert.Contains(t, dbtest.AuditActions(t, e.pool), "mcp_upstream.connect")

	at, exp, err := e.up.AccessToken(context.Background(), e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(at, "mcptest-at-"))
	assert.WithinDuration(t, time.Now().Add(time.Hour), exp, time.Minute)
	assert.Len(t, e.tokenRequests(), 1, "a valid token is not refreshed")
	noTokens(t, logs.String(), "the logs")
}

func TestCallbackRejects(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.NoError(t, err)
	q := e.authorize(t, u)

	assert.Equal(t, http.StatusUnauthorized, e.callback(nil, q).Code)
	cli := e.user
	cli.SessionID = [16]byte{} // a Bearer principal has no cookie session
	assert.Equal(t, http.StatusUnauthorized, e.callback(&cli, q).Code)

	w := e.callback(&e.other, q)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "invalid or expired authorization state")
	otherOrg := e.user
	otherOrg.OrgID = e.jira
	assert.Equal(t, http.StatusBadRequest, e.callback(&otherOrg, q).Code)

	bad := maps.Clone(q)
	st := []byte(bad.Get("state"))
	st[len(st)-2] ^= 1
	bad.Set("state", string(st))
	assert.Equal(t, http.StatusBadRequest, e.callback(&e.user, bad).Code)

	bad = maps.Clone(q)
	bad.Set("iss", "https://evil.example")
	w = e.callback(&e.user, bad)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "issuer mismatch")
	assert.Zero(t, e.rows(t))
	assert.Empty(t, e.tokenRequests(), "no code is exchanged for a refused callback")

	w = e.callback(&e.user, url.Values{"error": {"access_denied"}, "state": {q.Get("state")}})
	assert.Equal(t, http.StatusSeeOther, w.Code)
	assert.Equal(t, webURL+"/?mcp_error=access_denied", w.Header().Get("Location"))

	// A server announcing iss must send it.
	e.as.Set(func(c *mcptest.AuthConfig) { c.IssParam = true })
	u, err = e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.NoError(t, err)
	q = e.authorize(t, u)
	bad = maps.Clone(q)
	bad.Del("iss")
	assert.Equal(t, http.StatusBadRequest, e.callback(&e.user, bad).Code)
	assert.Equal(t, http.StatusSeeOther, e.callback(&e.user, q).Code, "the right iss passes")
	assert.Equal(t, 1, e.rows(t))
}

func TestAccessTokenRefresh(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	ctx := context.Background()
	first, _, err := e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err)

	e.expire(t, 30*time.Second)
	second, exp, err := e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err)
	assert.NotEqual(t, first, second)
	assert.WithinDuration(t, time.Now().Add(time.Hour), exp, time.Minute)
	tok := e.tokenRequests()
	require.Len(t, tok, 2)
	assert.Equal(t, "refresh_token", tok[1].Form.Get("grant_type"))
	assert.Equal(t, e.as.ResourceURL(), tok[1].Form.Get("resource"))
	assert.Equal(t, publicURL+"/oauth/mcp-client", tok[1].Form.Get("client_id"))
	again, _, err := e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err)
	assert.Equal(t, second, again, "the refreshed token is stored")

	_, _, err = e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, true)
	require.NoError(t, err)
	assert.Len(t, e.tokenRequests(), 2, "force right after a refresh keeps the token")

	e.expire(t, time.Hour)
	_, _, err = e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, true)
	require.NoError(t, err)
	assert.Len(t, e.tokenRequests(), 3, "force refreshes")

	e.expire(t, time.Hour)
	e.as.Set(func(c *mcptest.AuthConfig) { c.TokenDelay = 200 * time.Millisecond })
	var wg sync.WaitGroup
	got := make([]string, 2)
	for i := range got {
		wg.Go(func() {
			tok, _, err := e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, true)
			assert.NoError(t, err)
			got[i] = tok
		})
	}
	wg.Wait()
	assert.Len(t, e.tokenRequests(), 4, "the second force waits for the first and keeps its token")
	assert.Equal(t, 1, e.as.MaxConcurrentTokens())
	assert.Equal(t, got[0], got[1])
	assert.True(t, strings.HasPrefix(got[0], "mcptest-at-"))
}

func TestAccessTokenRevoked(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.InvalidGrant = true })
	e.expire(t, 30*time.Second)
	_, _, err := e.up.AccessToken(context.Background(), e.org, e.user.UserID, e.jira, false)
	require.ErrorIs(t, err, credential.ErrUpstreamNotConnected)
	assert.Zero(t, e.rows(t))
	var n int
	require.NoError(t, e.sys.QueryRow(context.Background(), `SELECT count(*) FROM audit_event WHERE action = 'mcp_upstream.disconnect'
		AND actor_kind = 'system' AND actor_user_id IS NULL AND data->>'reason' = 'invalid_grant' AND data->>'resource_id' = $1`,
		e.jira.String()).Scan(&n))
	assert.Equal(t, 1, n)

	_, _, err = e.up.AccessToken(context.Background(), e.org, e.user.UserID, e.jira, false)
	require.ErrorIs(t, err, credential.ErrUpstreamNotConnected, "no row")
}

func TestAccessTokenIssuerPinned(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.Issuer = "https://other.example" })
	e.expire(t, 30*time.Second)
	_, _, err := e.up.AccessToken(context.Background(), e.org, e.user.UserID, e.jira, true)
	require.ErrorContains(t, err, "issuer mismatch")
	assert.Len(t, e.tokenRequests(), 1, "no token request goes to a changed issuer")
	assert.Equal(t, 1, e.rows(t))
}

// TestCallbackRediscoversTokenEndpoint: the callback reads the resource's
// authorization server metadata again and sends the code only to the
// token endpoint of the issuer the authorization started at.
func TestCallbackRediscoversTokenEndpoint(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	assert.Equal(t, 2, e.as.Paths()["/.well-known/oauth-authorization-server"], "Connect and the callback read the metadata")

	other := mcptest.NewAuthServer(t)
	for name, change := range map[string]func(*mcptest.AuthConfig){
		// authServer: no metadata.
		"metadata gone": func(c *mcptest.AuthConfig) { c.NoMetadata = true },
		// authServer: go-sdk refuses metadata whose issuer is not the URL asked.
		"metadata of another issuer": func(c *mcptest.AuthConfig) { c.Issuer = "https://other.example" },
		// complete: valid metadata of another issuer than the state's.
		"issuer changed": func(c *mcptest.AuthConfig) { c.PRMServer = other.URL },
	} {
		t.Run(name, func(t *testing.T) {
			e := upSetup(t)
			e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
			u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
			require.NoError(t, err)
			q := e.authorize(t, u)
			e.as.Set(change)
			w := e.callback(&e.user, q)
			assert.Equal(t, webURL+"/?mcp_error=server_error", w.Header().Get("Location"))
			assert.Zero(t, e.rows(t))
			assert.Empty(t, e.tokenRequests(), "no code is exchanged")
			assert.Zero(t, other.Paths()["/token"], "no code goes to another authorization server")
		})
	}
}
