package identity

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestMemberDeletionHoldsOwners: the deletion of the member alice holds the owners
// of her organizations until it ends: a new role for alice and the deletion of the
// owner olga wait for it. Alice goes, olga stays the owner; another organization
// keeps what it has.
func TestMemberDeletionHoldsOwners(t *testing.T) {
	s := newDeletionStand(t)
	other := seedOrg(t, s.pool, "Other")
	bob := seedUser(t, s.pool, other, "bob", principal.RoleOwner)
	olga, _ := loginCtx(t, s.svc, "olga")
	require.NoError(t, s.svc.UpdateMemberRole(olga, s.alice, principal.RoleOwner), "control: the role can change")
	leave := deletionToken(olga, t, s.svc, s.mails)
	require.NoError(t, s.svc.UpdateMemberRole(olga, s.alice, principal.RoleMember))

	var promoted error
	first, second := dbtest.InOrder(t, s.pool,
		func() error { return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm) },
		func() error {
			svc := s.otherServer()
			promoted = svc.UpdateMemberRole(olga, s.alice, principal.RoleOwner)
			return svc.ConfirmAccountDeletion(olga, leave)
		},
		"SELECT 1 FROM one_time_token WHERE user_id = $1 AND kind = 'account_deletion' FOR UPDATE", s.alice)
	require.NoError(t, first)
	assert.ErrorIs(t, promoted, apperr.ErrNotFound, "alice is gone")
	assert.ErrorIs(t, second, apperr.ErrFailedPrecondition, "olga is the only owner")
	assert.False(t, s.exists(t))
	p, _ := principal.From(olga)
	assert.Equal(t, principal.RoleOwner, memberRole(t, s.pool, s.org, p.UserID))
	assert.Equal(t, principal.RoleOwner, memberRole(t, s.pool, other, bob))
}

// TestDeletionReadsNewRole: the account of the only owner is not deleted, also when the
// role is new.
func TestDeletionReadsNewRole(t *testing.T) {
	for name, remove := range deletions {
		t.Run(name, func(t *testing.T) {
			s := newDeletionStand(t)
			err := lockedDuring(t, s.pool, func() error { return remove(s) }, "",
				func(tx pgx.Tx) error {
					_, err := newStore(tx).LockOrgOwners(t.Context(), s.org)
					return err
				},
				func(tx pgx.Tx) error {
					err := newStore(tx).UpdateMemberRole(t.Context(), dbq.UpdateMemberRoleParams{OrgID: s.org, UserID: s.alice, Role: principal.RoleOwner})
					if err != nil {
						return err
					}
					return lock("DELETE FROM users WHERE login = 'olga'")(tx)
				})
			require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
			assert.ErrorContains(t, err, "sole owner of an organization")
			assert.True(t, s.exists(t))
		})
	}
}

// TestDeprovisionReadsNewRole: the only enabled owner is not disabled, also when the
// role is new. While olga stays an owner too, alice is disabled and the end of her
// sessions recorded.
func TestDeprovisionReadsNewRole(t *testing.T) {
	for name, stays := range map[string]bool{"the only owner": false, "a second owner": true} {
		t.Run(name, func(t *testing.T) {
			s := newDeletionStand(t)
			s.svc.SetDeprovisionDeps((&fakeDeps{}).deps())
			err := lockedDuring(t, s.pool, func() error { return s.deprovisionAlice(t.Context()) }, "",
				func(tx pgx.Tx) error {
					_, err := newStore(tx).LockOrgOwners(t.Context(), s.org)
					return err
				},
				func(tx pgx.Tx) error {
					return lock("UPDATE membership SET role = CASE WHEN user_id = $1 OR $2 THEN 'owner' ELSE 'member' END", s.alice, stays)(tx)
				})
			enabled := count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND role = 'owner' AND disabled_at IS NULL", s.org)
			assert.Equal(t, 1, enabled)
			if stays {
				require.NoError(t, err)
				assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM membership WHERE disabled_at IS NOT NULL AND sessions_revoked_at IS NOT NULL"))
				return
			}
			require.ErrorIs(t, err, ErrLastOwner)
		})
	}
}

// deprovisionAlice disables the membership of alice.
func (s deletionStand) deprovisionAlice(ctx context.Context) error {
	return asInstance(ctx, s.svc, func(tx pgx.Tx) error {
		return s.svc.Deprovision(ctx, tx, s.org, s.alice, ReasonSCIM, "scim:test")
	})
}

// TestDeletionLockOrder: a change of a member's role, the removal of the member and
// a deprovisioning meet the deletion of the member's account, of a member and of a
// second owner: whichever comes first, the other waits and none deadlocks.
func TestDeletionLockOrder(t *testing.T) {
	for name, change := range map[string]func(deletionStand, context.Context) error{
		"role": func(s deletionStand, olga context.Context) error {
			return s.svc.UpdateMemberRole(olga, s.alice, principal.RoleAdmin)
		},
		"remove":      func(s deletionStand, olga context.Context) error { return s.svc.RemoveMember(olga, s.alice) },
		"deprovision": deletionStand.deprovisionAlice,
	} {
		for _, role := range []string{principal.RoleMember, principal.RoleOwner} {
			stand := func(t *testing.T) (deletionStand, context.Context) {
				s := newDeletionStand(t)
				s.svc.SetDeprovisionDeps((&fakeDeps{}).deps())
				_, err := s.pool.Exec(t.Context(), "UPDATE membership SET role = $2 WHERE user_id = $1", s.alice, role)
				require.NoError(t, err)
				olga, _ := loginCtx(t, s.svc, "olga")
				return s, olga
			}
			t.Run(name+" after the deletion of the "+role, func(t *testing.T) {
				s, olga := stand(t)
				err := lockedDuring(t, s.pool, func() error { return change(s, olga) }, "", s.locked, s.deleted)
				require.ErrorIs(t, err, apperr.ErrNotFound)
				assert.False(t, s.exists(t))
			})
			t.Run(name+" before the deletion of the "+role, func(t *testing.T) {
				s, olga := stand(t)
				first, second := dbtest.InOrder(t, s.pool, func() error { return change(s, olga) }, s.deleteAlice,
					"SELECT 1 FROM membership WHERE user_id = $1 FOR UPDATE", s.alice)
				require.NoError(t, first)
				require.NoError(t, second)
				assert.False(t, s.exists(t))
			})
		}
	}
}

// TestDeletionMeetsSignIn: the deletion of an owner waits for a sign-in of the same
// owner, which locks the user and then the membership, without a deadlock.
func TestDeletionMeetsSignIn(t *testing.T) {
	s := newDeletionStand(t)
	_, err := s.pool.Exec(t.Context(), "UPDATE membership SET role = 'owner'")
	require.NoError(t, err)
	err = lockedDuring(t, s.pool, s.deleteAlice, "the sign-in locks the membership",
		lock("SELECT 1 FROM users WHERE id = $1 FOR SHARE", s.alice),
		lock("SELECT 1 FROM membership WHERE user_id = $1 FOR SHARE", s.alice))
	require.NoError(t, err)
	assert.False(t, s.exists(t))
}

// TestOwnersDeletedTogether: two owners of the same two organizations delete their
// accounts at once: one goes, the other stays, without a deadlock.
func TestOwnersDeletedTogether(t *testing.T) {
	s := newDeletionStand(t)
	other := seedOrg(t, s.pool, "Other")
	olga, _ := loginCtx(t, s.svc, "olga")
	p, _ := principal.From(olga)
	_, err := s.pool.Exec(t.Context(), "UPDATE membership SET role = 'owner'")
	require.NoError(t, err)
	_, err = s.pool.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner'), ($1, $3, 'owner')", other, s.alice, p.UserID)
	require.NoError(t, err)
	leave := deletionToken(olga, t, s.svc, s.mails)
	first, second := dbtest.InOrder(t, s.pool,
		func() error { return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm) },
		func() error { return s.otherServer().ConfirmAccountDeletion(olga, leave) },
		"SELECT 1 FROM membership WHERE org_id = $1 FOR UPDATE", other)
	require.NoError(t, first)
	assert.ErrorIs(t, second, apperr.ErrFailedPrecondition)
	assert.Equal(t, 2, count(t, s.pool, "SELECT count(*) FROM membership WHERE user_id = $1 AND role = 'owner'", p.UserID))
}
