package oauth_test

import (
	"context"
	"crypto/ecdsa"
	"maps"
	"net/http"
	"net/url"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// mcpTokens runs a CIMD login and the code exchange: the first tokens.
func (s cimdStand) mcpTokens(t *testing.T) tokenResponse {
	t.Helper()
	code, verifier := s.login(t)
	tr := s.token(t, codeForm(code, verifier, s.resource))
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	return tr
}

// requireMCPClaims asserts the claims of an MCP access token of s's member
// and agent: aud exactly the resource, act and the client kind, no run.
func requireMCPClaims(t *testing.T, s cimdStand, token string) {
	t.Helper()
	m := jwtPayload(t, token)
	assert.Equal(t, []any{s.resource}, m["aud"])
	assert.Equal(t, s.fx.MemberID.String(), m["sub"])
	assert.Equal(t, map[string]any{"sub": oauth.AgentScopePrefix + s.agents.agentID.String()}, m["act"])
	assert.NotContains(t, m, "werbot_run")
	assert.Equal(t, oauth.ClientKindCIMD, m["werbot_client_kind"])
	assert.Equal(t, s.fx.OrgID.String(), m["werbot_org"])
	assert.Equal(t, "mcp offline_access", m["scope"])
}

// TestMCPAccessTokenClaims: the code exchange of a URL client gives an
// access token for the MCP resource only, delegated to the consent's agent
// without a run; VerifyMCPAccessToken takes it, VerifyAccessToken does not.
func TestMCPAccessTokenClaims(t *testing.T) {
	s := newCIMDStand(t)
	ctx := context.Background()
	tr := s.mcpTokens(t)
	requireMCPClaims(t, s, tr.AccessToken)
	m := jwtPayload(t, tr.AccessToken)
	assert.InDelta(t, oauth.AccessTokenTTL.Seconds(), m["exp"].(float64)-m["iat"].(float64), 1)

	c, err := s.p.VerifyMCPAccessToken(ctx, tr.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, s.resource, c.Audience)
	assert.Equal(t, oauth.ClientKindCIMD, c.ClientKind)
	require.NotNil(t, c.AgentID)
	assert.Equal(t, s.agents.agentID, *c.AgentID)
	assert.Nil(t, c.RunID)
	assert.Equal(t, []string{"mcp", "offline_access"}, c.Scopes)
	assert.Equal(t, sessionOf(t, tr.AccessToken), c.CLISessionID, "jti is the cli_session")
	assert.Equal(t, s.fx.MemberID, c.UserID)
	assert.Equal(t, s.fx.OrgID, c.OrgID)

	_, err = s.p.VerifyAccessToken(ctx, tr.AccessToken)
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated, "the API verifier refuses an MCP token")
}

// TestMCPRefreshKeepsAudience: a URL client's refresh gives the same aud,
// act and client kind, never the agent-exchange audience; its token is no
// exchange subject; a foreign resource is invalid_target and the previous
// refresh token ends the session (stage 9).
func TestMCPRefreshKeepsAudience(t *testing.T) {
	s := newCIMDStand(t)
	first := s.mcpTokens(t)
	refresh := func(token string, resource ...string) tokenResponse {
		return s.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "resource": resource})
	}
	r := refresh(first.RefreshToken)
	require.Equal(t, http.StatusOK, r.Status, r.Error)
	requireMCPClaims(t, s, r.AccessToken)
	assert.NotContains(t, jwtPayload(t, r.AccessToken)["aud"], oauth.AudienceAgentExchange)
	_, err := s.p.VerifyMCPAccessToken(context.Background(), r.AccessToken)
	require.NoError(t, err)

	res := postToken(t, s.stand, agentForm(r.AccessToken, "claude-code"), "")
	assert.Equal(t, "invalid_grant", res.Error, "an MCP token is no exchange subject")
	assert.Empty(t, res.AccessToken)
	assert.Zero(t, s.agents.count())

	requireInvalidTarget(t, refresh(r.RefreshToken, "https://other/mcp"), "foreign resource")
	requireInvalidGrant(t, refresh(first.RefreshToken))
	var reason string
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT coalesce(revoke_reason, '') FROM cli_session").Scan(&reason))
	assert.Equal(t, "refresh_reuse", reason)
	requireInvalidGrant(t, refresh(r.RefreshToken))
}

// mcpSigner signs hand-made access tokens of s's issuer with its key: an
// MCP token of a random subject, changed by extra (a nil value deletes).
func mcpSigner(t *testing.T, s cimdStand) func(extra map[string]any) string {
	t.Helper()
	priv, ok := s.key.Key().(*ecdsa.PrivateKey)
	require.True(t, ok)
	return func(extra map[string]any) string {
		m := map[string]any{
			"iss": s.srv.URL, "sub": uuid.NewString(), "aud": []string{s.resource}, "jti": uuid.NewString(),
			"werbot_org": uuid.NewString(), "exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix(),
			"act": map[string]any{"sub": oauth.AgentScopePrefix + uuid.NewString()}, "werbot_client_kind": oauth.ClientKindCIMD,
			"scope": "mcp offline_access",
		}
		maps.Copy(m, extra)
		maps.DeleteFunc(m, func(_ string, v any) bool { return v == nil })
		return sign(t, jose.ES256, priv, s.key.ID(), m)
	}
}

// TestVerifyMCPAccessToken: aud exactly [MCPResource], act.sub
// agent:<uuid> and no werbot_run, besides the API verifier's rules; scope
// and client kind are reported, not required. API, agent and profile
// tokens never pass; without MCPResource nothing does.
func TestVerifyMCPAccessToken(t *testing.T) {
	s := newCIMDStand(t)
	ctx := context.Background()
	token := mcpSigner(t, s)
	c, err := s.p.VerifyMCPAccessToken(ctx, token(map[string]any{"scope": "openid", "werbot_client_kind": nil}))
	require.NoError(t, err, "scope and client kind are the caller's to check")
	assert.Equal(t, []string{"openid"}, c.Scopes)
	assert.Empty(t, c.ClientKind)

	for name, extra := range map[string]map[string]any{
		"api audience":       {"aud": []string{oauth.Audience}},
		"api and mcp":        {"aud": []string{oauth.Audience, s.resource}},
		"mcp and another":    {"aud": []string{s.resource, "https://other/mcp"}},
		"exchange audience":  {"aud": []string{oauth.AudienceAgentExchange}},
		"no audience":        {"aud": nil},
		"resource with path": {"aud": []string{s.resource + "/x"}},
		"no act":             {"act": nil},
		"act not agent":      {"act": map[string]any{"sub": uuid.NewString()}},
		"act agent not uuid": {"act": map[string]any{"sub": "agent:claude"}},
		"act nil uuid":       {"act": map[string]any{"sub": "agent:" + uuid.Nil.String()}},
		"with run":           {"werbot_run": uuid.NewString()},
		"no jti":             {"jti": nil},
		"no werbot_org":      {"werbot_org": nil},
		"sub not uuid":       {"sub": "alice"},
		"expired":            {"exp": time.Now().Add(-time.Minute).Unix()},
		"other iss":          {"iss": "https://evil.example"},
	} {
		_, err := s.p.VerifyMCPAccessToken(ctx, token(extra))
		assert.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
	}
	_, err = s.p.VerifyMCPAccessToken(ctx, "not.a.jwt")
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated)

	// A provider without MCPResource refuses every token, aud "" included.
	plain := newStand(t)
	priv, ok := plain.key.Key().(*ecdsa.PrivateKey)
	require.True(t, ok)
	_, err = plain.p.VerifyMCPAccessToken(ctx, sign(t, jose.ES256, priv, plain.key.ID(), map[string]any{
		"iss": plain.srv.URL, "sub": uuid.NewString(), "aud": []string{""}, "jti": uuid.NewString(),
		"werbot_org": uuid.NewString(), "exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix(),
		"act": map[string]any{"sub": oauth.AgentScopePrefix + uuid.NewString()},
	}))
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated)
}

// TestVerifyAccessTokenRefusesMCP: the API verifier is unchanged: a token
// for the MCP resource fails it with or without act.
func TestVerifyAccessTokenRefusesMCP(t *testing.T) {
	s := newCIMDStand(t)
	token := mcpSigner(t, s)
	for name, extra := range map[string]map[string]any{
		"mcp token":        nil,
		"mcp without act":  {"act": nil, "werbot_client_kind": nil},
		"mcp with run":     {"werbot_run": uuid.NewString()},
		"mcp as a string":  {"aud": s.resource},
		"mcp and exchange": {"aud": []string{s.resource, oauth.AudienceAgentExchange}},
	} {
		_, err := s.p.VerifyAccessToken(context.Background(), token(extra))
		assert.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
	}
}

// TestVerifyAgentWithoutRun: act without werbot_run is an MCP token only;
// with aud werbot-api, alone or beside the MCP resource, both verifiers
// refuse it.
func TestVerifyAgentWithoutRun(t *testing.T) {
	s := newCIMDStand(t)
	ctx := context.Background()
	token := mcpSigner(t, s)
	for name, aud := range map[string][]string{
		"api":         {oauth.Audience},
		"api and mcp": {oauth.Audience, s.resource},
	} {
		raw := token(map[string]any{"aud": aud})
		_, err := s.p.VerifyAccessToken(ctx, raw)
		assert.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
		_, err = s.p.VerifyMCPAccessToken(ctx, raw)
		assert.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
	}
}
