package oauth_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestRevokeAgentProfilesActor: each revoked profile is audited
// agent.profile.revoke by the actor as a user, or by the system when the
// actor is uuid.Nil.
func TestRevokeAgentProfilesActor(t *testing.T) {
	s := newStand(t)
	ctx := t.Context()
	for _, actor := range []uuid.UUID{s.fx.AdminID, uuid.Nil} {
		agent := dbtest.Agent(t, s.pool, s.fx.OrgID, s.fx.MemberID, "a"+uuid.NewString()[:8])
		prof, _ := newProfile(t, s, agent)
		var revoked []uuid.UUID
		require.NoError(t, dbx.InOrg(ctx, s.pool, s.fx.OrgID, uuid.Nil, func(tx pgx.Tx) (err error) {
			revoked, err = oauth.RevokeAgentProfiles(ctx, tx, s.fx.OrgID, agent, actor, "agent_frozen")
			return err
		}))
		assert.Equal(t, []uuid.UUID{prof.ID}, revoked, "the revoked sessions, for agentic to end their runs")
		var by *uuid.UUID
		var kind string
		require.NoError(t, s.pool.QueryRow(ctx, `SELECT actor_user_id, actor_kind FROM audit_event
			WHERE action = 'agent.profile.revoke' AND target_id = $1`, prof.ID.String()).Scan(&by, &kind))
		if actor == uuid.Nil {
			assert.Equal(t, "system", kind)
			assert.Nil(t, by)
		} else {
			assert.Equal(t, "user", kind)
			assert.Equal(t, &actor, by)
		}
	}
}
