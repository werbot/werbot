package principal_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestRequireRole(t *testing.T) {
	_, err := principal.Require(context.Background())
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated)
	_, err = principal.RequireRole(context.Background(), principal.RoleOwner)
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated)

	p := principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), Role: principal.RoleMember,
		AuthMethod: principal.AuthMethodOAuth, CLISessionID: uuid.New()}
	ctx := principal.With(context.Background(), p)
	got, ok := principal.From(ctx)
	require.True(t, ok)
	assert.Equal(t, p, got)
	_, err = principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)

	p.Role = principal.RoleAdmin
	got, err = principal.RequireRole(principal.With(context.Background(), p), principal.RoleOwner, principal.RoleAdmin)
	require.NoError(t, err)
	assert.Equal(t, p, got)
}

func TestIsAgentManager(t *testing.T) {
	id := uuid.New()
	assert.False(t, principal.Principal{}.IsAgent())
	assert.True(t, principal.Principal{AgentID: &id}.IsAgent())
	assert.True(t, principal.Principal{RunID: &id}.IsAgent())
	assert.True(t, principal.Principal{Role: principal.RoleOwner}.Manager())
	assert.True(t, principal.Principal{Role: principal.RoleAdmin}.Manager())
	assert.False(t, principal.Principal{Role: principal.RoleMember}.Manager())
}

// TestRequireInstanceAdmin: the flag alone decides, whatever the role, and
// an agent run token never passes, even with the flag.
func TestRequireInstanceAdmin(t *testing.T) {
	assert.ErrorIs(t, principal.RequireInstanceAdmin(t.Context()), apperr.ErrUnauthenticated)
	for _, role := range []string{principal.RoleOwner, principal.RoleAdmin, principal.RoleMember} {
		p := principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), Role: role, InstanceAdmin: true}
		require.NoError(t, principal.RequireInstanceAdmin(principal.With(t.Context(), p)), "positive control: %s", role)

		agent := p
		agent.AgentID, agent.RunID = new(uuid.New()), new(uuid.New())
		p.InstanceAdmin = false
		for name, p := range map[string]principal.Principal{"no flag": p, "agent": agent} {
			err := principal.RequireInstanceAdmin(principal.With(t.Context(), p))
			assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "%s: %s", role, name)
			assert.EqualError(t, err, "instance admin required: permission denied")
		}
	}
}
