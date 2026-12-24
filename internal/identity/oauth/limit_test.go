package oauth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// polled reports whether a poll of userCode reached the storage.
func polled(t *testing.T, s stand, userCode string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, s.pool.QueryRow(context.Background(),
		"SELECT last_poll_at IS NOT NULL FROM oauth_device_code WHERE user_code = $1", userCode).Scan(&ok))
	return ok
}

// TestTokenGuard: POST /oauth/token counts per IP; token exchange requests
// share the count and a device flow works under the limit; past TokenPerIP
// in a minute the answer is 429 with Retry-After 60 and the request never
// reaches the storage. Discovery and the device endpoint are not limited.
func TestTokenGuard(t *testing.T) {
	s := newStand(t)
	dbtest.OneRateWindow(t, s.app)
	dr := startDevice(t, s.srv)
	require.NoError(t, s.p.ApproveDeviceCode(context.Background(), cookieAs(s.fx, s.fx.MemberID), dr.UserCode))
	exchange := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "client_id": {oauth.ClientCLI},
		"subject_token": {"x"}, "subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"}}
	for i := range oauth.TokenPerIP - 2 {
		er := postToken(t, s, exchange, "")
		require.Equal(t, http.StatusBadRequest, er.Status, "request %d: %s", i+1, er.Error)
	}
	tr := poll(t, s.srv, dr.DeviceCode)
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	er := postToken(t, s, exchange, "")
	require.Equal(t, http.StatusBadRequest, er.Status, "the last request within the limit")

	next := startDevice(t, s.srv)
	res, err := http.PostForm(s.srv.URL+"/oauth/token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id": {oauth.ClientCLI}, "device_code": {next.DeviceCode}})
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	var body map[string]string
	require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
	assert.Equal(t, http.StatusTooManyRequests, res.StatusCode)
	assert.Equal(t, "60", res.Header.Get("Retry-After"))
	assert.Equal(t, map[string]string{"error": "too_many_requests"}, body)
	assert.False(t, polled(t, s, next.UserCode), "the refused request never reaches the storage")
	_, _ = getJSON(t, s.srv.URL+"/.well-known/openid-configuration")
}

// TestTokenLimitStoreErrorDenies: when the rate store fails, the token
// endpoint refuses (fail-closed) before the storage, and so does an approval.
func TestTokenLimitStoreErrorDenies(t *testing.T) {
	s := newStand(t)
	dr := startDevice(t, s.srv)
	_, err := dbtest.OwnerPool(t, s.pool).Exec(context.Background(), "DROP TABLE rate_limit")
	require.NoError(t, err)
	tr := poll(t, s.srv, dr.DeviceCode)
	assert.Equal(t, http.StatusInternalServerError, tr.Status)
	assert.Equal(t, "server_error", tr.Error)
	assert.False(t, polled(t, s, dr.UserCode))
	require.Error(t, s.p.ApproveDeviceCode(context.Background(), cookieAs(s.fx, s.fx.MemberID), dr.UserCode))
	assert.Equal(t, "pending", deviceStatus(t, s, dr.UserCode), "nor is one approved")
}

// TestApprovalLimit: the sign-ins and the agent profiles that a user approves share one
// count; past ApprovalsPerUser in a minute each of them is refused and stays pending,
// while another user approves it. What is refused before costs nothing. The count is
// over before the transaction of an approval begins, so that a refused one locks
// nothing: both get by with one connection.
func TestApprovalLimit(t *testing.T) {
	s := newCIMDStand(t)
	dbtest.OneRateWindow(t, s.app)
	cfg := s.app.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	p, _ := serveWith(t, one, s.keys, s.agents, s.srv.URL, s.doc.resolver(s.app))
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, challenge := pkce()
	agent := dbtest.Agent(t, s.pool, s.fx.OrgID, s.fx.MemberID, "ops")
	foreign := dbtest.Agent(t, s.pool, s.fx.OrgID, s.fx.OtherMemberID, "ops")
	approvals := func(agent uuid.UUID) map[string]func(principal.Principal) error {
		code, cli, mcp := startDevice(t, s.srv).UserCode, authorize(t, s.srv, challenge, nil), s.authorize(t, challenge)
		return map[string]func(principal.Principal) error{
			"device code": func(pr principal.Principal) error { return p.ApproveDeviceCode(ctx, pr, code) },
			"sign-in":     func(pr principal.Principal) error { _, err := p.ApproveAuthRequest(ctx, pr, cli); return err },
			"MCP client":  func(pr principal.Principal) error { _, err := p.ApproveAuthRequest(ctx, pr, mcp); return err },
			"profile": func(pr principal.Principal) error {
				_, _, err := p.CreateAgentProfile(ctx, pr, agent, 0, "build-box")
				return err
			},
		}
	}
	member, other := cookieAs(s.fx, s.fx.MemberID), cookieAs(s.fx, s.fx.OtherMemberID)
	counted := func() (n int) {
		require.NoError(t, s.pool.QueryRow(ctx, "SELECT coalesce(sum(count), 0) FROM rate_limit WHERE key NOT LIKE 'cimd:%'").Scan(&n))
		return n
	}

	bearer := member
	bearer.AuthMethod = principal.AuthMethodOAuth
	require.ErrorIs(t, p.ApproveDeviceCode(ctx, member, "BCDF-GHJK"), apperr.ErrNotFound)
	require.ErrorIs(t, p.ApproveDeviceCode(ctx, bearer, startDevice(t, s.srv).UserCode), apperr.ErrPermissionDenied)
	_, err = p.ApproveAuthRequest(ctx, member, uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Zero(t, counted(), "no approval")

	first := approvals(agent)
	for name, approve := range first {
		require.NoError(t, approve(member), name)
	}
	assert.Equal(t, len(first), counted(), "each one counts")
	for range oauth.ApprovalsPerUser - len(first) {
		_, _, err := p.CreateAgentProfile(ctx, member, uuid.New(), 0, "")
		require.ErrorIs(t, err, apperr.ErrNotFound)
	}
	ensured := len(s.agents.ensureCalls())
	again := member
	again.SessionID = uuid.New()
	for name, approve := range approvals(foreign) {
		require.ErrorIs(t, approve(member), apperr.ErrResourceExhausted, name)
		require.ErrorIs(t, approve(again), apperr.ErrResourceExhausted, "%s: from another session", name)
		assert.Len(t, s.agents.ensureCalls(), ensured, "%s: no agent is made", name)
		require.NoError(t, approve(other), "%s: another user approves the same one", name)
		ensured = len(s.agents.ensureCalls())
	}
}

// TestDevicePollSlowDown: a pending code polled again within
// DevicePollInterval gets slow_down (RFC 8628 §3.5); after the interval it is
// pending again. An approved code answers with tokens at once.
func TestDevicePollSlowDown(t *testing.T) {
	s := newStand(t)
	dr := startDevice(t, s.srv)
	assert.Equal(t, "authorization_pending", poll(t, s.srv, dr.DeviceCode).Error)
	tr := poll(t, s.srv, dr.DeviceCode)
	assert.Equal(t, http.StatusBadRequest, tr.Status)
	assert.Equal(t, "slow_down", tr.Error)

	_, err := s.pool.Exec(context.Background(), "UPDATE oauth_device_code SET last_poll_at = now() - interval '6 seconds' WHERE user_code = $1", dr.UserCode)
	require.NoError(t, err)
	assert.Equal(t, "authorization_pending", poll(t, s.srv, dr.DeviceCode).Error)

	require.NoError(t, s.p.ApproveDeviceCode(context.Background(), cookieAs(s.fx, s.fx.MemberID), dr.UserCode))
	tr = poll(t, s.srv, dr.DeviceCode)
	assert.Equal(t, http.StatusOK, tr.Status, tr.Error)
	assert.Equal(t, 5*time.Second, oauth.DevicePollInterval)
}
