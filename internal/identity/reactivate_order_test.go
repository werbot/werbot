package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestReactivateRefusalOrder: who may not enable the member hears of that alone, an
// enabled member is left as is, and only then count the state of the organization and,
// after it, the plan, which has no place left here. busy: another transaction changes the
// organization. The caller can go on in tx after each refusal.
func TestReactivateRefusalOrder(t *testing.T) {
	const busy = "busy"
	for state, refusal := range map[string]string{
		orgstate.Active:          "plan limit reached: active_humans",
		orgstate.Suspended:       orgstate.ErrSuspended.Error(),
		orgstate.PendingDeletion: orgstate.ErrPendingDeletion.Error(),
		busy:                     "organization is being changed, try again later: unavailable",
	} {
		t.Run(state, func(t *testing.T) {
			s := newLimitStand(t)
			alice := principal.Principal{OrgID: s.a, UserID: userIDByLogin(t, s.pool, "alice"), Role: principal.RoleOwner}
			adam := principal.Principal{OrgID: s.a, UserID: seedUser(t, s.pool, s.a, "adam", principal.RoleAdmin), Role: principal.RoleAdmin}
			former := principal.Principal{OrgID: s.a, UserID: adam.UserID, Role: principal.RoleOwner}
			bob, oscar := disabledUser(t, s.pool, s.a, "bob", principal.RoleMember), disabledUser(t, s.pool, s.a, "oscar", principal.RoleOwner)
			s.room(0)
			if state == busy {
				tx, err := s.pool.Begin(t.Context())
				require.NoError(t, err)
				defer tx.Rollback(t.Context()) //nolint:errcheck // releases the organization
				_, err = tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE", s.a)
				require.NoError(t, err)
			} else {
				s.setState(s.a, state)
			}
			before := s.state()
			module := func(user uuid.UUID) (err error) {
				require.NoError(t, dbx.InOrg(t.Context(), s.svc.pool, s.a, uuid.Nil, func(tx pgx.Tx) error {
					err = s.svc.Reactivate(t.Context(), tx, s.a, user, "scim:x")
					_, usable := tx.Exec(t.Context(), "SELECT 1")
					return usable
				}))
				return err
			}

			require.EqualError(t, module(uuid.New()), errNoMember.Error())
			require.EqualError(t, s.svc.ReactivateMember(t.Context(), alice, uuid.New()), errNoMember.Error())
			require.ErrorIs(t, s.svc.ReactivateMember(t.Context(), former, bob), apperr.ErrPermissionDenied)
			require.ErrorIs(t, s.svc.ReactivateMember(t.Context(), adam, oscar), apperr.ErrPermissionDenied)
			require.NoError(t, module(adam.UserID), "enabled")
			require.NoError(t, s.svc.ReactivateMember(t.Context(), alice, adam.UserID), "enabled")
			require.EqualError(t, module(bob), refusal)
			require.EqualError(t, s.svc.ReactivateMember(t.Context(), alice, bob), refusal)
			assert.Equal(t, before, s.state())
		})
	}
}

// TestReactivateMeetsAccountDeletion: the owner who asked for the deletion of the
// organization deletes the account, which locks the owners and then clears deleted_by. An
// enabling that is refused there waits for it with the organization free.
func TestReactivateMeetsAccountDeletion(t *testing.T) {
	s := newDeletionStand(t)
	agent := dbtest.Agent(t, s.pool, s.org, s.alice, "claude")
	bob := disabledUser(t, s.pool, s.org, "bob", principal.RoleMember)
	_, err := s.pool.Exec(t.Context(), setState, s.org, orgstate.PendingDeletion)
	require.NoError(t, err)
	_, err = s.pool.Exec(t.Context(), "UPDATE organization SET deleted_by = $2 WHERE id = $1", s.org, s.alice)
	require.NoError(t, err)
	deleted, enabled := dbtest.InOrder(t, s.pool, s.deleteAlice, func() error {
		return dbx.InOrg(t.Context(), s.svc.pool, s.org, uuid.Nil, func(tx pgx.Tx) error { return s.svc.Reactivate(t.Context(), tx, s.org, bob, "scim:x") })
	}, "SELECT FROM agent WHERE id = $1 FOR UPDATE", agent)
	require.NoError(t, deleted)
	require.ErrorIs(t, enabled, orgstate.ErrPendingDeletion)
	assert.False(t, s.exists(t))
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM organization WHERE id = $1 AND deleted_by IS NULL", s.org))
}

// TestSuspensionWaitsForReactivation: an enabling that saw the organization active holds it
// until the end, so a suspension that comes meanwhile sees the member enabled.
func TestSuspensionWaitsForReactivation(t *testing.T) {
	s := newLimitStand(t)
	alice := principal.Principal{OrgID: s.a, UserID: userIDByLogin(t, s.pool, "alice"), Role: principal.RoleOwner}
	bob := disabledUser(t, s.pool, s.a, "bob", principal.RoleMember)
	var seen bool
	enabled, suspended := dbtest.InOrder(t, s.pool, func() error { return s.svc.ReactivateMember(t.Context(), alice, bob) }, func() error {
		return dbx.System(t.Context(), s.svc.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), setState, s.a, orgstate.Suspended); err != nil {
				return err
			}
			return tx.QueryRow(t.Context(), "SELECT disabled_at IS NULL FROM membership WHERE org_id = $1 AND user_id = $2", s.a, bob).Scan(&seen)
		})
	}, "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", s.a, bob)
	require.NoError(t, enabled)
	require.NoError(t, suspended)
	assert.True(t, seen)
}
