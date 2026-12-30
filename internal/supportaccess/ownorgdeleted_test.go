package supportaccess

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// homeStand is a stand whose home, the only own organization of staff, can be deleted: Mia,
// an instance admin, is an owner of k too. c is another customer.
type homeStand struct {
	*stand
	k   uuid.UUID
	c   dbtest.Tenant
	mia principal.Principal
}

func newHomeStand(t *testing.T) *homeStand {
	t.Helper()
	s := &homeStand{stand: newStand(t)}
	s.k, s.c = dbtest.Org(t, s.pool), dbtest.NewTenant(t, s.pool, "c")
	s.mia = principal.Principal{UserID: s.newStaff(t, "Mia"), OrgID: s.k, InstanceAdmin: true}
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')", s.k, s.mia.UserID)
	return s
}

// mark deletes home up to its purge.
func (s *homeStand) mark(signOut func(context.Context, pgx.Tx, uuid.UUID) error) error {
	_, err := s.lifecycle(signOut).DeleteByAdmin(context.Background(), s.mia, s.home)
	return err
}

func (s *homeStand) resume(t *testing.T) {
	t.Helper()
	require.NoError(t, s.lifecycle(nil).Resume(t.Context(), s.mia, s.home))
}

// starts are what a person needs an own organization for. Each is prepared, and then done
// by the function that it returns.
var starts = map[string]func(s *homeStand, t *testing.T) func() error{
	"request": func(s *homeStand, _ *testing.T) func() error {
		return func() error { _, err := s.create(s.ask()); return err }
	},
	"emergency": func(s *homeStand, _ *testing.T) func() error {
		return func() error { _, err := s.create(s.ask(emergency)); return err }
	},
	"approve": func(s *homeStand, t *testing.T) func() error {
		r := s.waiting(t)
		return func() error {
			_, err := s.svc.Approve(context.Background(), owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}
	},
	"grant": func(s *homeStand, t *testing.T) func() error {
		r := s.waiting(t)
		return func() error { return s.grant(r) }
	},
}

// inC is the change of a request into one to c.
func (s *homeStand) inC(in *NewRequest) { in.OrgID = s.c.ID }

// again ends the open request of staff to a, and lets a day pass since the last emergency.
func (s *homeStand) again(t *testing.T) {
	t.Helper()
	id := one[uuid.UUID](t, s.stand, "SELECT id FROM support_access_request WHERE requested_by = $1 AND org_id = $2 AND status IN ('pending', 'active')", s.staff, s.a.ID)
	_, err := s.svc.End(t.Context(), principal.Principal{UserID: s.staff}, id)
	require.NoError(t, err)
	s.exec(t, "UPDATE support_access_request SET started_at = started_at - interval '2 days' WHERE org_id = $1", s.a.ID)
}

// TestOwnOrgBeingDeleted: while the only own organization of a person is being deleted, no
// request, emergency access or start of theirs passes, also not for a request from before,
// which stays as it was. A second own organization is enough, taking the deletion back
// opens the way again, and a suspended own organization counts as before. A running access
// to another customer is no own membership: it does not open the way.
func TestOwnOrgBeingDeleted(t *testing.T) {
	for name, prepare := range starts {
		t.Run(name, func(t *testing.T) {
			s := newHomeStand(t)
			require.NoError(t, prepare(s, t)(), "control")
			s.again(t)

			do, elsewhere := prepare(s, t), s.active(t, s.inC)
			require.NoError(t, s.mark(s.ids.RevokeOrgSessions))
			before, requests := s.all(t), one[string](t, s.stand, "SELECT json_agg(r ORDER BY id)::text FROM support_access_request r")
			require.Equal(t, statusActive, s.now(t, elsewhere.ID).Status, "control")
			err := do()
			require.ErrorIs(t, err, ErrNoOwnOrg)
			require.EqualError(t, err, "requester needs an enabled membership in an organization of their own that is neither blocked nor being deleted, and no disabled membership in any: failed precondition")
			assert.Equal(t, before, s.all(t))
			assert.Equal(t, requests, one[string](t, s.stand, "SELECT json_agg(r ORDER BY id)::text FROM support_access_request r"))
			s.resume(t)
			require.NoError(t, do(), "restored")
			s.again(t)

			do = prepare(s, t)
			require.NoError(t, s.mark(s.ids.RevokeOrgSessions))
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.k, s.staff)
			require.NoError(t, do(), "one of two is being deleted")
			s.again(t)
			s.resume(t)

			s.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.k, s.staff)
			require.NoError(t, s.lifecycle(s.ids.RevokeOrgSessions).Suspend(t.Context(), s.mia, s.home))
			require.NoError(t, prepare(s, t)(), "a suspended one")
		})
	}
}

// TestOwnOrgDeletionKeepsAccess: an access that runs when the only own organization is
// marked for deletion goes on, and its person can end it.
func TestOwnOrgDeletionKeepsAccess(t *testing.T) {
	s := newHomeStand(t)
	r := s.active(t)
	require.NoError(t, s.mark(s.ids.RevokeOrgSessions))
	require.NoError(t, s.svc.Expire(t.Context()))
	assert.Equal(t, r, s.now(t, r.ID))
	_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.NoError(t, err)
	_, err = s.svc.End(t.Context(), principal.Principal{UserID: s.staff}, r.ID)
	require.NoError(t, err)
	assert.Zero(t, s.members(t, r))
}

// TestStartMeetsOwnOrgDeletion: an approval and the mark of the only own organization at the
// same moment do not wait for each other. An approval that looked before the mark was
// stored counts as one from before: the access goes on. The next request is refused.
func TestStartMeetsOwnOrgDeletion(t *testing.T) {
	check := func(t *testing.T, s *homeStand, r Request) {
		t.Helper()
		assert.Equal(t, orgstate.PendingDeletion, one[string](t, s.stand, "SELECT state FROM organization WHERE id = $1", s.home))
		assert.Equal(t, statusActive, s.now(t, r.ID).Status)
		assert.Equal(t, 1, s.members(t, r))
		s.again(t)
		_, err := s.create(s.ask(emergency))
		require.ErrorIs(t, err, ErrNoOwnOrg)
	}
	approve := func(s *homeStand, r Request) error {
		_, err := s.svc.Approve(context.Background(), owner(s.a.ID, s.a.Owner), r.ID)
		return err
	}
	t.Run("approval first", func(t *testing.T) {
		s := newHomeStand(t)
		r := s.waiting(t)
		s.svc.cfg.Identity = between{s.ids, func() {
			require.NoError(t, <-s.started(t, func() error { return s.mark(s.ids.RevokeOrgSessions) }))
		}}
		require.NoError(t, approve(s, r))
		s.svc.cfg.Identity = s.ids
		check(t, s, r)
	})
	t.Run("mark first", func(t *testing.T) {
		s := newHomeStand(t)
		r := s.waiting(t)
		require.NoError(t, s.mark(func(ctx context.Context, tx pgx.Tx, org uuid.UUID) error {
			require.NoError(t, <-s.started(t, func() error { return approve(s, r) }), "nothing is stored yet")
			return s.ids.RevokeOrgSessions(ctx, tx, org)
		}))
		check(t, s, r)
	})
}

// TestStartLocksDeletedOwnOrg: the membership in an own organization that is being deleted
// is locked too, although another one opens the way: when it is disabled at the same
// moment, that waits for the start and ends the access.
func TestStartLocksDeletedOwnOrg(t *testing.T) {
	s := newHomeStand(t)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.k, s.staff)
	r := s.waiting(t)
	require.NoError(t, s.mark(s.ids.RevokeOrgSessions))
	var done <-chan error
	s.svc.cfg.Identity = between{s.ids, func() {
		done = s.started(t, func() error {
			return s.system(func(tx pgx.Tx) error {
				return s.ids.Deprovision(context.Background(), tx, s.home, s.staff, identity.ReasonSCIM, "scim:1")
			})
		})
		assert.Empty(t, done, "it waits")
	}}
	_, err := s.svc.Approve(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.NoError(t, err)
	require.NoError(t, <-done)
	_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.Error(t, err)
}
