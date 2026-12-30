package supportaccess

import (
	"bytes"
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// newTwoHomesStand is a homeStand whose staff belong to k too, where somebody else is
// disabled.
func newTwoHomesStand(t *testing.T) *homeStand {
	t.Helper()
	s := newHomeStand(t)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.k, s.staff)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role, disabled_at, disabled_reason) VALUES ($1, $2, 'member', now(), 'scim')", s.k, s.a.Member)
	return s
}

// disable takes staff the membership in home.
func (s *homeStand) disable(tx pgx.Tx) error {
	return s.ids.Deprovision(context.Background(), tx, s.home, s.staff, identity.ReasonSCIM, "scim:1")
}

// TestOwnMembershipDisabled: whoever is disabled in one of two own organizations starts
// nothing, also not by a request from before, and also when that organization is being
// deleted. Enabled again or removed there they can, by the other organization. That
// somebody else is disabled does not matter, nor that a temporary membership at another
// customer is: the loss has disabled it, and nobody has closed the access yet.
func TestOwnMembershipDisabled(t *testing.T) {
	for name, prepare := range starts {
		t.Run(name, func(t *testing.T) {
			s := newTwoHomesStand(t)
			require.NoError(t, prepare(s, t)(), "control")
			s.again(t)

			do, elsewhere := prepare(s, t), s.active(t, s.inC)
			require.NoError(t, s.system(s.disable))
			refused := func(when string) {
				t.Helper()
				before, requests := s.all(t), one[string](t, s.stand, "SELECT coalesce(json_agg(r ORDER BY id)::text, '') FROM support_access_request r")
				require.ErrorIs(t, do(), ErrNoOwnOrg, when)
				assert.Equal(t, before, s.all(t), when)
				assert.Equal(t, requests, one[string](t, s.stand, "SELECT coalesce(json_agg(r ORDER BY id)::text, '') FROM support_access_request r"), when)
			}
			refused("disabled")
			require.NoError(t, s.mark(s.ids.RevokeOrgSessions))
			refused("and that organization is being deleted")
			s.resume(t)
			require.NoError(t, s.system(func(tx pgx.Tx) error { return s.ids.Reactivate(t.Context(), tx, s.home, s.staff, "scim:1") }))
			require.Equal(t, 1, one[int](t, s.stand, "SELECT count(*) FROM membership WHERE support_request_id = $1 AND disabled_at IS NOT NULL", elsewhere.ID), "control")
			require.NoError(t, do(), "enabled again")
			s.again(t)

			do = prepare(s, t)
			require.NoError(t, s.system(s.disable))
			refused("disabled once more")
			require.NoError(t, s.ids.RemoveMember(principal.With(t.Context(), owner(s.home, s.mia.UserID)), s.staff))
			require.NoError(t, do(), "removed: nothing is left that refuses")
		})
	}
}

// TestStartMeetsDisabling: one of two own organizations disables staff at the same moment
// as an access starts. Whichever comes second waits for the first. The access is over or
// refused in either order, and the next one is refused, although the other membership
// stays.
func TestStartMeetsDisabling(t *testing.T) {
	over := func(t *testing.T, s *homeStand) {
		t.Helper()
		_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
		require.Error(t, err, "at once")
		require.NoError(t, s.svc.Expire(t.Context()))
		assert.Zero(t, one[int](t, s.stand, "SELECT count(*) FROM membership WHERE support_request_id IS NOT NULL"))
		s.exec(t, "UPDATE support_access_request SET status = 'expired' WHERE status = 'pending'")
		s.exec(t, "UPDATE support_access_request SET started_at = started_at - interval '2 days'")
		_, err = s.create(s.ask(emergency))
		require.ErrorIs(t, err, ErrNoOwnOrg)
	}
	for name, prepare := range starts {
		if name != "request" { // it starts nothing
			t.Run(name+" first", func(t *testing.T) {
				s := newTwoHomesStand(t)
				do := prepare(s, t)
				var done <-chan error
				s.svc.cfg.Identity = between{s.ids, func() {
					done = s.started(t, func() error { return s.system(s.disable) })
					assert.Empty(t, done, "it waits")
				}}
				require.NoError(t, do())
				s.svc.cfg.Identity = s.ids
				require.NoError(t, <-done)
				require.Equal(t, 1, one[int](t, s.stand, "SELECT count(*) FROM support_access_request WHERE started_at IS NOT NULL"), "control: it has started")
				over(t, s)
			})
		}
		t.Run("disabled before "+name, func(t *testing.T) {
			s := newTwoHomesStand(t)
			do := prepare(s, t)
			var done <-chan error
			require.NoError(t, s.system(func(tx pgx.Tx) error {
				err := s.disable(tx)
				done = s.started(t, do)
				assert.Empty(t, done, "it waits")
				return err
			}))
			require.ErrorIs(t, <-done, ErrNoOwnOrg)
			over(t, s)
		})
	}
}

// TestApproveMeetsChangeOfMember: staff are a member of the customer, enabled or not, and the
// directory disables them there while an owner approves their request. A change of a member
// locks the owners and then the member. The approval takes them in the same order, so it only
// waits, and then refuses.
func TestApproveMeetsChangeOfMember(t *testing.T) {
	for name, disabled := range map[string]string{"disabled": "now(), 'scim'", "enabled": "NULL, NULL"} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			r := s.waiting(t)
			s.exec(t, "INSERT INTO membership (org_id, user_id, role, disabled_at, disabled_reason) VALUES ($1, $2, 'member', "+disabled+")", s.a.ID, s.staff)
			approver := dbtest.User(t, s.pool, s.a.ID, principal.RoleOwner)
			require.Negative(t, bytes.Compare(s.staff[:], approver[:]), "control: by the ids the member comes first")
			var done <-chan error
			require.NoError(t, s.system(func(tx pgx.Tx) error {
				_, err := tx.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND role = 'owner' AND disabled_at IS NULL ORDER BY user_id FOR UPDATE", s.a.ID) // as Deprovision begins
				require.NoError(t, err)
				done = s.started(t, func() error {
					_, err := s.svc.Approve(context.Background(), owner(s.a.ID, approver), r.ID)
					return err
				})
				assert.Empty(t, done, "it waits")
				return s.ids.Deprovision(t.Context(), tx, s.a.ID, s.staff, identity.ReasonSCIM, "scim:1")
			}))
			refusal := <-done
			require.ErrorContains(t, refusal, "already a member")
			assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(apperr.ToConnect(refusal)), refusal)
			assert.Equal(t, r, s.now(t, r.ID))
			assert.Zero(t, s.members(t, r))
		})
	}
}

// TestApproveMeetsEnabling: an owner approves a request while somebody else is enabled in
// the customer, by the directory or by the other owner. Whichever comes first, both succeed.
func TestApproveMeetsEnabling(t *testing.T) {
	const gate = "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE"
	for by, enable := range map[string]func(s *stand, user uuid.UUID) error{
		"directory": func(s *stand, user uuid.UUID) error {
			return dbx.InOrg(context.Background(), s.pool, s.a.ID, uuid.Nil, func(tx pgx.Tx) error {
				return s.ids.Reactivate(context.Background(), tx, s.a.ID, user, "scim:1")
			})
		},
		"owner": func(s *stand, user uuid.UUID) error {
			return s.ids.ReactivateMember(context.Background(), owner(s.a.ID, s.second), user)
		},
	} {
		for _, first := range []string{"approval", "enabling"} {
			t.Run(first+" first, "+by, func(t *testing.T) {
				s := newStand(t)
				r := s.waiting(t)
				approver := dbtest.User(t, s.pool, s.a.ID, principal.RoleOwner)
				other := dbtest.User(t, s.pool, s.a.ID, principal.RoleMember)
				s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", s.a.ID, other)
				approval := func() error {
					_, err := s.svc.Approve(context.Background(), owner(s.a.ID, approver), r.ID)
					return err
				}
				enabling := func() error { return enable(s, other) }
				before, after, stop := approval, enabling, approver // each stops at the last row it locks
				if first == "enabling" {
					before, after, stop = enabling, approval, other
				}
				firstErr, secondErr := dbtest.InOrder(t, s.sys, before, after, gate, s.a.ID, stop)
				require.NoError(t, firstErr)
				require.NoError(t, secondErr)
				assert.Equal(t, statusActive, s.now(t, r.ID).Status)
				assert.Equal(t, 1, one[int](t, s, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND disabled_at IS NULL", s.a.ID, other))
			})
		}
	}
}
