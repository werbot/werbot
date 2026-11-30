package credential_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/credential"
)

// preregistered makes jira a pre-registered client with a stored secret and connects the member.
func preregistered(t *testing.T, e *upEnv) {
	t.Helper()
	r := e.res[e.jira]
	r.ClientID = "werbot-app"
	e.res[e.jira] = r
	require.NoError(t, e.svc.Set(e.ctx(e.user), e.org, e.jira, credential.SlotPrimary, connector.CredentialOAuthClientSecret, []byte("s3cret-value")))
	e.connect(t)
}

// TestAccessTokenOneConnectionPool: a refresh never needs a second pool
// connection while it holds the row lock, so it completes on a pool of one.
func TestAccessTokenOneConnectionPool(t *testing.T) {
	e := upSetup(t)
	preregistered(t, e)
	cfg, err := pgxpool.ParseConfig(e.url)
	require.NoError(t, err)
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	up := credential.NewUpstream(credential.New(one, e.box), e.res, fakeAccessible(keys(e.res)),
		credential.UpstreamConfig{PublicURL: publicURL, WebURL: webURL, HTTPClient: e.as.Client()})

	e.expire(t, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err = up.AccessToken(ctx, e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err)
	tok := e.tokenRequests()
	require.Len(t, tok, 2)
	assert.Equal(t, "refresh_token", tok[1].Form.Get("grant_type"))
	assert.NotEmpty(t, tok[1].Authorization, "the secret is sent")
}

// TestAccessTokenFreshTakesNoLock: a valid token is read while another
// transaction holds the row lock.
func TestAccessTokenFreshTakesNoLock(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	tx, err := e.pool.Begin(context.Background())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(context.Background(), "SELECT 1 FROM mcp_upstream_token WHERE user_id = $1 FOR UPDATE", e.user.UserID)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err = e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err)
}

// TestAccessTokenKeepsRefreshToken: a refresh answer without a refresh
// token keeps the previous one, so the next refresh works too.
func TestAccessTokenKeepsRefreshToken(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD, c.KeepRefresh = true, true })
	e.connect(t)
	for i := range 2 {
		e.expire(t, 30*time.Second)
		_, _, err := e.up.AccessToken(context.Background(), e.org, e.user.UserID, e.jira, false)
		require.NoError(t, err, "refresh %d", i+1)
	}
	assert.Len(t, e.tokenRequests(), 3)
}

// TestAccessTokenRefreshFailsSoft: an unreachable token endpoint keeps a
// still-valid token unless the caller forces a new one; the returned expiry
// is the stored one.
func TestAccessTokenRefreshFailsSoft(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	ctx := context.Background()
	cur, _, err := e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err)

	e.as.Set(func(c *mcptest.AuthConfig) { c.TokenDown = true })
	e.expire(t, 30*time.Second)
	got, _, err := e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err)
	assert.Equal(t, cur, got)
	_, _, err = e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, true)
	require.Error(t, err, "force needs a new token")
	assert.Equal(t, 1, e.rows(t), "a failed refresh keeps the row")

	e.as.Set(func(c *mcptest.AuthConfig) { c.TokenDown = false })
	_, exp, err := e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, true)
	require.NoError(t, err)
	var stored time.Time
	require.NoError(t, e.pool.QueryRow(ctx, "SELECT expires_at FROM mcp_upstream_token WHERE user_id = $1", e.user.UserID).Scan(&stored))
	assert.True(t, stored.Equal(exp), "the expiry is the database's: %v vs %v", stored, exp)
}

// TestCallbackRechecksAccess: a member who lost access to the resource
// before the callback gets no token; a malformed error is not reflected.
func TestCallbackRechecksAccess(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.NoError(t, err)
	q := e.authorize(t, u)
	e.up = credential.NewUpstream(e.svc, e.res, fakeAccessible(nil), credential.UpstreamConfig{PublicURL: publicURL, WebURL: webURL, HTTPClient: e.as.Client()})
	w := e.callback(&e.user, q)
	assert.Equal(t, http.StatusSeeOther, w.Code)
	assert.Equal(t, webURL+"/?mcp_error=server_error", w.Header().Get("Location"))
	assert.Zero(t, e.rows(t))
	assert.Empty(t, e.tokenRequests(), "no code is exchanged")

	for _, bad := range []string{"Sign in again at evil.example", "access_denied\"", string(make([]byte, 65))} {
		w = e.callback(&e.user, map[string][]string{"error": {bad}})
		assert.Equal(t, webURL+"/?mcp_error=server_error", w.Header().Get("Location"), bad)
	}
}

// TestCallbackRefusesChangedResource: a callback whose resource changed
// its url or oauth_client_id since Connect stores no token and writes no
// connect audit event, although the code is valid.
func TestCallbackRefusesChangedResource(t *testing.T) {
	for name, change := range map[string]func(*credential.MCPUpstream){
		"url":             func(r *credential.MCPUpstream) { r.URL += "/v2" },
		"oauth_client_id": func(r *credential.MCPUpstream) { r.ClientID = "werbot-app" },
	} {
		t.Run(name, func(t *testing.T) {
			e := upSetup(t)
			e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
			u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
			require.NoError(t, err)
			q := e.authorize(t, u)
			r := e.res[e.jira]
			change(&r)
			e.res[e.jira] = r
			w := e.callback(&e.user, q)
			assert.Equal(t, http.StatusSeeOther, w.Code)
			assert.Equal(t, webURL+"/?mcp_error=server_error", w.Header().Get("Location"))
			assert.Zero(t, e.rows(t))
			assert.Empty(t, e.tokenRequests(), "no code is exchanged")
			_, _, err = e.up.AccessToken(context.Background(), e.org, e.user.UserID, e.jira, false)
			require.ErrorIs(t, err, credential.ErrUpstreamNotConnected)
			var n int
			require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_event WHERE action = 'mcp_upstream.connect'
				AND data->>'resource_id' = $1`, e.jira.String()).Scan(&n))
			assert.Zero(t, n)
		})
	}
}

// TestAccessTokenReplansOnReconnect: a refresh planned for a client the row
// no longer has is planned again with the stored one, never sent as is.
func TestAccessTokenReplansOnReconnect(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	e.expire(t, time.Hour)
	tok, err := credential.RefreshStale(context.Background(), e.up, e.org, e.user.UserID, e.jira, "stale-client")
	require.NoError(t, err)
	assert.NotEmpty(t, tok)
	reqs := e.tokenRequests()
	require.Len(t, reqs, 2)
	assert.Equal(t, publicURL+"/oauth/mcp-client", reqs[1].Form.Get("client_id"))
}

// TestAccessTokenRefreshSurvivesCancel: a caller that goes away once the
// server answered a refresh still gets the rotated refresh token stored, so
// the next refresh works.
func TestAccessTokenRefreshSurvivesCancel(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	e.connect(t)
	e.expire(t, 30*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.as.Set(func(c *mcptest.AuthConfig) { c.OnToken = cancel })
	_, _, _ = e.up.AccessToken(ctx, e.org, e.user.UserID, e.jira, false)
	require.Error(t, ctx.Err())

	e.as.Set(func(c *mcptest.AuthConfig) { c.OnToken = nil })
	e.expire(t, 30*time.Second)
	_, _, err := e.up.AccessToken(context.Background(), e.org, e.user.UserID, e.jira, false)
	require.NoError(t, err, "the rotated refresh token was stored")
	assert.Len(t, e.tokenRequests(), 3)
}
