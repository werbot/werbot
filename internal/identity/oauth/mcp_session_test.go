package oauth_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestExchangeRefusesMCPSubject: an MCP client session is never a token
// exchange subject, whatever the subject token claims: its own MCP token
// (act), and tokens of its session with the API or the agent-exchange
// audience; no run starts.
func TestExchangeRefusesMCPSubject(t *testing.T) {
	s := newCIMDStand(t)
	tr := s.mcpTokens(t)
	mcpSession := sessionOf(t, tr.AccessToken)
	token := mcpSigner(t, s)
	for name, subject := range map[string]string{
		"its MCP token": tr.AccessToken,
		"api audience on the session": token(map[string]any{
			"sub": s.fx.MemberID.String(), "jti": mcpSession.String(), "werbot_org": s.fx.OrgID.String(),
			"aud": []string{oauth.Audience}, "act": nil, "werbot_client_kind": nil, "scope": nil,
		}),
		"exchange audience on the session": token(map[string]any{
			"sub": s.fx.MemberID.String(), "jti": mcpSession.String(), "werbot_org": s.fx.OrgID.String(),
			"aud": []string{oauth.AudienceAgentExchange}, "act": nil, "werbot_client_kind": nil, "scope": nil,
		}),
	} {
		res := postToken(t, s.stand, agentForm(subject, "claude-code"), "")
		assert.Equal(t, "invalid_grant", res.Error, name)
		assert.Empty(t, res.AccessToken, name)
	}
	assert.Zero(t, s.agents.count(), "no refused exchange starts a run")

	res := postToken(t, s.stand, agentForm(sponsorToken(t, s.stand, s.fx.MemberID), "claude-code"), "")
	assert.Equal(t, http.StatusOK, res.Status, "a person's token still exchanges: %s", res.Description)
}

// TestAgentProfilesExcludeMCPSessions: an MCP client session of an agent is
// not one of its profiles: not listed, not counted against
// MaxAgentProfiles, not revoked as a profile.
func TestAgentProfilesExcludeMCPSessions(t *testing.T) {
	s := newStand(t)
	ctx := context.Background()
	p := s.fx.Principal(s.fx.MemberID)
	agent := dbtest.Agent(t, s.pool, s.fx.OrgID, s.fx.MemberID, "ops")
	mcp := s.fx.MCPSession(t, s.pool, s.fx.MemberID, agent)

	for range oauth.MaxAgentProfiles {
		newProfile(t, s, agent)
	}
	_, _, err := s.p.CreateAgentProfile(ctx, p, agent, 0, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "the limit counts profiles only")

	list, err := s.p.ListAgentProfiles(ctx, p, &agent)
	require.NoError(t, err)
	assert.Len(t, list, oauth.MaxAgentProfiles)
	for _, prof := range list {
		assert.NotEqual(t, mcp, prof.ID, "an MCP session is listed as a profile")
	}
	owner := s.fx.Principal(s.fx.OwnerID)
	list, err = s.p.ListAgentProfiles(ctx, owner, nil)
	require.NoError(t, err)
	assert.NotContains(t, profileIDs(list), mcp)

	assert.ErrorIs(t, s.p.RevokeAgentProfile(ctx, p, mcp), apperr.ErrNotFound)
	assert.ErrorIs(t, s.p.RevokeAgentProfile(ctx, owner, mcp), apperr.ErrNotFound)
	var revoked bool
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT revoked_at IS NOT NULL FROM cli_session WHERE id = $1", mcp).Scan(&revoked))
	assert.False(t, revoked)
}

func profileIDs(list []oauth.AgentProfile) []uuid.UUID {
	ids := make([]uuid.UUID, len(list))
	for i, p := range list {
		ids[i] = p.ID
	}
	return ids
}
