package oauth_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// authorizeFor starts a request of the metadata document client that asks for
// the organization hint.
func (s cimdStand) authorizeFor(t *testing.T, hint string) uuid.UUID {
	t.Helper()
	_, challenge := pkce()
	_, loc := location(t, s.authorizeURL(challenge, hintParam(hint)))
	id, err := uuid.Parse(loc.Query().Get("id"))
	require.NoError(t, err)
	return id
}

// TestApproveCIMDOrgMismatch: the same for a client known by its metadata
// document; a refusal creates no agent and audits no consent.
func TestApproveCIMDOrgMismatch(t *testing.T) {
	s := newCIMDStand(t)
	acme, globex := twoOrgs(t, s.stand)
	id := s.authorizeFor(t, "acme")
	info, err := s.p.GetAuthRequest(t.Context(), globex, id)
	require.NoError(t, err)
	assert.Equal(t, "acme", info.OrgHint)

	_, err = s.p.ApproveAuthRequest(t.Context(), globex, id)
	requireMismatch(t, err)
	assert.Empty(t, s.agents.ensureCalls(), "an agent after a refusal")
	requireUntouched(t, s.stand, id)

	_, err = s.p.ApproveAuthRequest(t.Context(), acme, id)
	require.NoError(t, err)
	assert.Len(t, s.agents.ensureCalls(), 1)
	assert.Equal(t, 1, count(t, s.stand, "audit_event WHERE action = 'mcp.consent' AND org_id = $1", acme.OrgID))
}

// TestConsentCIMDOrgHint: in an organization the client did not ask for the
// consent page gets the request with its hint and nothing that depends on
// that organization (no agent, no limits, not whether it accepts the client),
// and approval stays refused. Without a hint, or in the organization asked
// for, the client domains of the caller's organization decide as before.
func TestConsentCIMDOrgHint(t *testing.T) {
	var refusing uuid.UUID // the organization that accepts other client domains only
	s := newCIMDStandWith(t, func(_ context.Context, org uuid.UUID) ([]string, error) {
		if org == refusing {
			return []string{"corp.example"}, nil
		}
		return nil, nil
	})
	acme, globex := twoOrgs(t, s.stand)
	id := s.authorizeFor(t, "Acme")
	want := oauth.ClientInfo{
		ClientID: s.doc.clientID, Hostname: "Claude Code", IP: netip.MustParseAddr("127.0.0.1"),
		Scopes: []string{"mcp", "offline_access"}, OrgHint: "Acme",
	}
	for _, refusing = range []uuid.UUID{uuid.Nil, globex.OrgID} {
		info, err := s.p.GetAuthRequest(t.Context(), globex, id)
		require.NoError(t, err)
		assert.Equal(t, want, info, "the same answer whether the organization accepts the client or not")
		_, err = s.p.ApproveAuthRequest(t.Context(), globex, id)
		requireMismatch(t, err)
	}
	assert.Empty(t, s.agents.previewed)
	assert.Empty(t, s.agents.ensureCalls())
	requireUntouched(t, s.stand, id)

	for _, hint := range []string{"", "Globex"} {
		_, err := s.p.GetAuthRequest(t.Context(), globex, s.authorizeFor(t, hint))
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, hint)
	}
	info, err := s.p.GetAuthRequest(t.Context(), acme, id)
	require.NoError(t, err)
	assert.Equal(t, "claude-code", info.AgentName)
	assert.Equal(t, "Claude Code", info.ClientName)
	assert.Equal(t, "127.0.0.1", info.Hostname)
	assert.Equal(t, "Acme", info.OrgHint)
}
