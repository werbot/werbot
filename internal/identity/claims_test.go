package identity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// UserClaims has the profile and the names of the user's teams in the asked
// organization only, ascending; a user outside it is not found.
func TestUserClaims(t *testing.T) {
	svc, pool, _ := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	orgA, orgB := seedOrg(t, pool, "a"), seedOrg(t, pool, "b")
	owner := seedUser(t, pool, orgA, "owner-a", "owner")
	member := seedUser(t, pool, orgA, "alice", "member")
	ownerB := seedUser(t, pool, orgB, "owner-b", "owner")
	_, err := sys.Exec(context.Background(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", orgB, member)
	require.NoError(t, err)

	ctxA := principal.With(context.Background(), principal.Principal{UserID: owner, OrgID: orgA, Role: "owner"})
	ctxB := principal.With(context.Background(), principal.Principal{UserID: ownerB, OrgID: orgB, Role: "owner"})
	for _, name := range []string{"zeta", "alpha", "mid"} {
		team, err := svc.CreateTeam(ctxA, name)
		require.NoError(t, err)
		if name != "mid" { // a team the user is not in
			require.NoError(t, svc.AddTeamMember(ctxA, team.ID, member))
		}
	}
	other, err := svc.CreateTeam(ctxB, "only-in-b")
	require.NoError(t, err)
	require.NoError(t, svc.AddTeamMember(ctxB, other.ID, member))

	got, err := svc.UserClaims(context.Background(), orgA, member)
	require.NoError(t, err)
	assert.Equal(t, UserClaims{Email: "alice@example.com", Login: "alice", Name: "alice", Groups: []string{"alpha", "zeta"}}, got, "nobody verified the email")

	_, err = sys.Exec(context.Background(), "UPDATE users SET email_verified_at = now() WHERE id = $1", member)
	require.NoError(t, err)
	got, err = svc.UserClaims(context.Background(), orgA, member)
	require.NoError(t, err)
	assert.True(t, got.EmailVerified)

	got, err = svc.UserClaims(context.Background(), orgB, member)
	require.NoError(t, err)
	assert.Equal(t, []string{"only-in-b"}, got.Groups, "another organization's teams are its own")

	got, err = svc.UserClaims(context.Background(), orgA, owner)
	require.NoError(t, err)
	assert.Empty(t, got.Groups)

	_, err = svc.UserClaims(context.Background(), orgA, ownerB)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a user of another organization")
}
