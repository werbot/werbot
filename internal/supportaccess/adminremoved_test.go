package supportaccess

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// removeAdmin takes the right of an instance admin from user for by, as internal/instance
// does in one transaction.
func (s *stand) removeAdmin(by, user uuid.UUID) error {
	return s.system(func(tx pgx.Tx) error {
		if _, err := s.ids.RemoveInstanceAdmin(context.Background(), tx, by, user); err != nil {
			return err
		}
		return s.svc.AdminRemoved(context.Background(), tx, user)
	})
}

// TestAdminRemoved: with the right of an instance admin the requests of the person that
// wait expire, each with one event in the journal of its organization, and nobody can
// approve them. An access that goes on is over at the same moment, and the job closes it.
// The request of somebody else waits on.
func TestAdminRemoved(t *testing.T) {
	s := newStand(t)
	olaf, c := s.newStaff(t, "Olaf"), dbtest.NewTenant(t, s.pool, "c")
	toA := s.waiting(t)
	toC := s.waiting(t, func(in *NewRequest) { in.OrgID = c.ID })
	require.NoError(t, s.grant(toC))
	ofOlaf := s.waiting(t, by(olaf))
	inA, inC, mails := len(s.events(t, &s.a.ID)), len(s.events(t, &c.ID)), len(s.mails(t))

	require.NoError(t, s.removeAdmin(olaf, s.staff))
	assert.Equal(t, "expired", s.now(t, toA.ID).Status)
	expired := event{"support_access.expire", "system", "support_access_request", toA.ID.String(), nil,
		map[string]any{"support_request_id": toA.ID.String(), "requester_name": s.name, "reason": "requester_not_admin"}}
	assert.Equal(t, []event{expired}, s.events(t, &s.a.ID)[inA:])
	_, err := s.svc.Approve(t.Context(), owner(s.a.ID, s.a.Owner), toA.ID)
	require.ErrorIs(t, err, ErrNotPending)
	assert.Zero(t, s.members(t, toA))
	assert.Equal(t, statusPending, s.now(t, ofOlaf.ID).Status)

	assert.Equal(t, "requester_not_admin", dbtest.SupportState(t, s.pool, toC.ID))
	assert.Len(t, s.events(t, &c.ID), inC, "the job tells the end of the access")
	require.NoError(t, s.svc.Expire(t.Context()))
	require.NoError(t, s.svc.Expire(t.Context()))
	assert.Equal(t, statusEnded, s.now(t, toC.ID).Status)
	assert.Equal(t, []string{"support_access.end"}, actions(s.events(t, &c.ID)[inC:]))
	assert.Equal(t, []event{expired}, s.events(t, &s.a.ID)[inA:], "one event")
	assert.Len(t, s.mails(t), mails)

	_, err = s.svc.Approve(t.Context(), owner(s.a.ID, s.a.Owner), ofOlaf.ID)
	require.NoError(t, err, "control")
}

// TestAdminRemovedMeetsApproval: an owner approves while the right of the requester is
// taken away. Whichever comes first, no access goes on and nothing waits, and neither is
// the victim of a deadlock.
func TestAdminRemovedMeetsApproval(t *testing.T) {
	s := newStand(t)
	olaf := s.newStaff(t, "Olaf")
	approved := 0
	again := func() Request {
		s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", s.staff)
		s.exec(t, "DELETE FROM support_access_request")
		return s.waiting(t)
	}
	for range 40 {
		r := again()
		var approval, removal error
		var wg sync.WaitGroup
		wg.Go(func() { _, approval = s.svc.Approve(context.Background(), owner(s.a.ID, s.a.Owner), r.ID) })
		wg.Go(func() { removal = s.removeAdmin(olaf, s.staff) })
		wg.Wait()
		require.NoError(t, removal)
		if approval == nil {
			approved++
			require.Equal(t, "requester_not_admin", dbtest.SupportState(t, s.pool, r.ID))
		} else {
			require.ErrorIs(t, approval, apperr.ErrFailedPrecondition)
			require.Zero(t, s.members(t, r))
			require.Equal(t, "expired", s.now(t, r.ID).Status)
		}
	}
	t.Logf("approved first: %d of 40", approved)

	r := again()
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = s.ids.RemoveInstanceAdmin(t.Context(), tx, olaf, s.staff)
	require.NoError(t, err)
	require.NoError(t, s.svc.AdminRemoved(t.Context(), tx, s.staff))
	done := s.started(t, func() error {
		_, err := s.svc.Approve(context.Background(), owner(s.a.ID, s.a.Owner), r.ID)
		return err
	})
	require.Empty(t, done, "the approval waits")
	require.NoError(t, tx.Commit(t.Context()))
	require.ErrorIs(t, <-done, ErrNotPending)
	assert.Zero(t, s.members(t, r))
}
