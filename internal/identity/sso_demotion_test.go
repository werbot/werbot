package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// liveSession reports whether token still opens its cookie session.
func liveSession(t *testing.T, svc *Service, token string) bool {
	t.Helper()
	_, err := svc.AuthenticateSession(context.Background(), token)
	if err != nil {
		require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	}
	return err == nil
}

// twoOwners is an organization with an identity provider and the owners alice
// and bob; ctx is alice's, session a cookie session of bob there.
func twoOwners(t *testing.T, svc *Service, pool *pgxpool.Pool) (ctx context.Context, org, bob uuid.UUID, session string) {
	t.Helper()
	org = seedOrg(t, pool, "Acme")
	seedProvider(t, pool, org, "Corp", true)
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	bob = seedUser(t, pool, org, "bob", principal.RoleOwner)
	ctx, _ = loginCtx(t, svc, "alice")
	return ctx, org, bob, sessionIn(t, svc, pool, bob, org)
}

// TestDemotedOwnerSSOEnforced: an owner who loses the role while the setting
// is on loses the cookie sessions of the organization, also when the owner
// does it; CLI sessions and other organizations stay, and so do the sessions
// of a member who was no owner.
func TestDemotedOwnerSSOEnforced(t *testing.T) {
	s := newCLIStand(t)
	ctx, org, bob, session := twoOwners(t, s.svc, s.pool)
	other := seedOrg(t, s.pool, "Other")
	join(t, s.pool, other, bob, principal.RoleMember)
	elsewhere := sessionIn(t, s.svc, s.pool, bob, other)
	s.cliLogin(t, org, bob)
	carol := seedUser(t, s.pool, org, "carol", principal.RoleAdmin)
	require.NoError(t, setSSO(ctx, s.svc, true))
	carols := sessionIn(t, s.svc, s.pool, carol, org) // as her IdP login opens it
	require.True(t, liveSession(t, s.svc, session), "positive control: the setting keeps an owner's session")

	require.NoError(t, s.svc.UpdateMemberRole(ctx, bob, principal.RoleOwner))
	assert.True(t, liveSession(t, s.svc, session), "still an owner")
	require.NoError(t, s.svc.UpdateMemberRole(ctx, carol, principal.RoleMember))
	assert.True(t, liveSession(t, s.svc, carols), "carol was no owner")

	require.NoError(t, s.svc.UpdateMemberRole(ctx, bob, principal.RoleAdmin))
	assert.False(t, liveSession(t, s.svc, session), "bob is no longer an owner")
	assert.True(t, liveSession(t, s.svc, elsewhere), "bob's session in Other")
	assert.Equal(t, map[[2]uuid.UUID]string{{bob, org}: ""}, cliRevokes(t, s.pool), "bob's CLI session")

	require.NoError(t, s.svc.UpdateMemberRole(ctx, bob, principal.RoleOwner))
	p, err := principal.Require(ctx)
	require.NoError(t, err)
	require.NoError(t, s.svc.UpdateMemberRole(ctx, p.UserID, principal.RoleMember))
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM user_session WHERE org_id = $1 AND user_id = $2", org, p.UserID), "alice's current session")
}

// TestDemotedOwnerDuringPurge: the purge has deleted the settings already. An owner who
// loses the role keeps it, and the answer says why.
func TestDemotedOwnerDuringPurge(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx, org, bob, _ := twoOwners(t, svc, pool)
	require.NoError(t, svc.UpdateMemberRole(ctx, bob, principal.RoleAdmin), "control")
	require.NoError(t, svc.UpdateMemberRole(ctx, bob, principal.RoleOwner), "control")
	_, err := dbtest.SystemPool(t, pool).Exec(t.Context(), "DELETE FROM org_setting WHERE org_id = $1", org)
	require.NoError(t, err)
	require.ErrorIs(t, svc.UpdateMemberRole(ctx, bob, principal.RoleAdmin), orgstate.ErrPurging)
	assert.Equal(t, principal.RoleOwner, memberRole(t, pool, org, bob))
}

// TestDemotedOwnerSSOOff: with the setting off the session goes on in the new role.
func TestDemotedOwnerSSOOff(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx, _, bob, session := twoOwners(t, svc, pool)

	require.NoError(t, svc.UpdateMemberRole(ctx, bob, principal.RoleMember))
	p, err := svc.AuthenticateSession(t.Context(), session)
	require.NoError(t, err)
	assert.Equal(t, principal.RoleMember, p.Role)
}

// TestDemotedOwnerDuringSSOChange: an owner who loses the role while the
// setting is being turned on keeps no session, whichever commits first.
func TestDemotedOwnerDuringSSOChange(t *testing.T) {
	none := func(pgx.Tx) error { return nil }
	t.Run("setting first", func(t *testing.T) {
		svc, pool, _ := newTestService(t)
		ctx, org, bob, session := twoOwners(t, svc, pool)
		p, err := principal.Require(ctx)
		require.NoError(t, err)

		require.NoError(t, lockedDuring(t, pool, func() error { return svc.UpdateMemberRole(ctx, bob, principal.RoleMember) }, "",
			func(tx pgx.Tx) error { // as UpdateSettings
				if _, err := newStore(tx).LockOrgSettings(t.Context(), org); err != nil {
					return err
				}
				return writeSSOEnforced(t.Context(), newStore(tx), p, false, true)
			}, none))
		assert.Equal(t, principal.RoleMember, memberRole(t, pool, org, bob))
		assert.False(t, liveSession(t, svc, session), "the demotion waits for the setting and ends the session")
	})
	t.Run("demotion first", func(t *testing.T) {
		svc, pool, _ := newTestService(t)
		ctx, org, bob, session := twoOwners(t, svc, pool)

		require.NoError(t, lockedDuring(t, pool, func() error { return setSSO(ctx, svc, true) }, "",
			func(tx pgx.Tx) error { // as UpdateMemberRole
				st := newStore(tx)
				if err := st.UpdateMemberRole(t.Context(), dbq.UpdateMemberRoleParams{OrgID: org, UserID: bob, Role: principal.RoleMember}); err != nil {
					return err
				}
				return endFormerOwnerSessions(t.Context(), st, org, bob, principal.RoleOwner, principal.RoleMember)
			}, none))
		assert.True(t, ssoEnforced(t, pool, org))
		assert.False(t, liveSession(t, svc, session), "the setting waits for the demotion and ends the session")
	})
}
