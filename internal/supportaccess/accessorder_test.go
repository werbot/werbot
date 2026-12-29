package supportaccess

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestRolesEndAccessesByPerson: a group that takes the role of two people ends their
// accesses by the id of the person, whatever the order of their rows: two such changes in
// different organizations do not wait for each other. While it waits for the access of
// the first person it has nothing of the second one.
func TestRolesEndAccessesByPerson(t *testing.T) {
	s := newLossStand(t)
	low, high := s.newStaff(t, "Kim"), s.newStaff(t, "Lee")
	if bytes.Compare(low[:], high[:]) > 0 {
		low, high = high, low
	}
	home, _ := s.customer(t)
	for _, id := range []uuid.UUID{high, low} { // the order of the rows
		s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'admin')", home, id)
	}
	for range 100 {
		dbtest.User(t, s.pool, home, principal.RoleMember)
	}
	_, err := dbtest.OwnerPool(t, s.pool).Exec(t.Context(), "ANALYZE membership") // as autovacuum does: PostgreSQL then reads the rows in their order
	require.NoError(t, err)
	accesses := []Request{s.active(t, by(low)), s.active(t, by(high))}

	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = tx.Exec(t.Context(), heldQueue, s.a.ID, low)
	require.NoError(t, err)
	done := s.started(t, func() error {
		return roleWays["group"](context.Background(), s, home, uuid.Nil, principal.RoleMember, []uuid.UUID{high, low})
	})
	require.Equal(t, 1, s.inQueue(t, s.a.ID, low), "control: it waits for the first person")
	assert.True(t, one[bool](t, s, "SELECT pg_try_advisory_xact_lock_shared(support_end_queue($1, $2))", s.a.ID, high))
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-done)
	for _, r := range accesses {
		assert.Equal(t, "requester_not_admin", dbtest.SupportState(t, s.pool, r.ID))
	}
}

// TestOrgDeletionEndsAccessesByPerson: the deletion of the organization ends the accesses by
// the id of the person, whoever asked first, as a group that takes the role of both does.
// While it waits for the first one it has nothing of the second one.
func TestOrgDeletionEndsAccessesByPerson(t *testing.T) {
	s := newLossStand(t)
	low, high := s.staff, s.newStaff(t, "Kim")
	if bytes.Compare(low[:], high[:]) > 0 {
		low, high = high, low
	}
	s.active(t, by(high))
	s.active(t, by(low))
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = tx.Exec(t.Context(), heldQueue, s.a.ID, low)
	require.NoError(t, err)
	done := s.started(t, func() error { return s.deleteOrg(t, s.ids.RevokeOrgSessions) })
	require.Equal(t, 1, s.inQueue(t, s.a.ID, low), "it waits for the first person")
	assert.True(t, one[bool](t, s, "SELECT pg_try_advisory_xact_lock_shared(support_end_queue($1, $2))", s.a.ID, high))
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-done)
	s.nothingOpen(t)
}

// TestApproveMeetsAccountDeletion: a member of both organizations deletes the account while
// an owner approves the request of an owner of the other one. The deletion locks the owners
// of both, in the order of the approval: whichever comes first, and whichever organization
// has the lower id, both succeed.
func TestApproveMeetsAccountDeletion(t *testing.T) {
	for _, later := range []bool{false, true} { // the customer has the higher id
		for _, first := range []string{"approval", "deletion"} {
			for _, stop := range []string{"approver", "requester"} { // the row at which the first one waits
				t.Run(fmt.Sprintf("later %v, %s first, at the %s", later, first, stop), func(t *testing.T) {
					s := newLossStand(t)
					org, boss := s.a.ID, s.a.Owner
					if later {
						org, boss = s.customer(t)
					}
					require.Equal(t, later, bytes.Compare(org[:], s.home[:]) > 0, "control")
					r := s.waiting(t, func(in *NewRequest) { in.OrgID = org })
					gone := dbtest.User(t, s.pool, org, principal.RoleMember)
					s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.home, gone)
					before := func() error {
						_, err := s.svc.Approve(context.Background(), owner(org, boss), r.ID)
						return err
					}
					after := func() error { return changes[wholeAccount](context.Background(), s, gone) }
					if first == "deletion" {
						before, after = after, before
					}
					at := map[string][]any{"approver": {org, boss}, "requester": {s.home, s.staff}}[stop]
					firstErr, secondErr := dbtest.InOrder(t, s.sys, before, after, "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", at...)
					require.NoError(t, firstErr)
					require.NoError(t, secondErr)
					assert.Equal(t, "open", dbtest.SupportState(t, s.pool, r.ID))
					assert.Zero(t, one[int](t, s, "SELECT count(*) FROM users WHERE id = $1", gone))
				})
			}
		}
	}
}
