package supportaccess

import (
	"bytes"
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestDecisionMeetsOrgDeletion: a decision, an end by the person and the job meet the
// deletion of the organization. Whichever comes second waits, but for the job, which
// leaves the request to the next run. There is no deadlock, the deletion always succeeds,
// and each request has one end. TestMeetsOrgDeletion has the requests and the starts.
func TestDecisionMeetsOrgDeletion(t *testing.T) {
	ctx := context.Background()
	for name, op := range map[string]struct {
		ready func(*stand, *testing.T, ...func(*NewRequest)) Request
		do    func(s *stand, r Request) error
		late  error // the answer after the deletion
	}{
		"approve": {(*stand).waiting, func(s *stand, r Request) error {
			_, err := s.svc.Approve(ctx, owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, orgstate.ErrPendingDeletion},
		"deny": {(*stand).waiting, func(s *stand, r Request) error {
			_, err := s.svc.Deny(ctx, owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, orgstate.ErrPendingDeletion},
		"revoke": {(*stand).active, func(s *stand, r Request) error {
			_, err := s.svc.Revoke(ctx, owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, ErrNotActive},
		"end": {(*stand).active, func(s *stand, r Request) error {
			_, err := s.svc.End(ctx, principal.Principal{UserID: s.staff}, r.ID)
			return err
		}, ErrNotActive},
		"withdraw": {(*stand).waiting, func(s *stand, r Request) error {
			_, err := s.svc.End(ctx, principal.Principal{UserID: s.staff}, r.ID)
			return err
		}, ErrNotActive},
	} {
		t.Run(name+" first", func(t *testing.T) {
			s := newLossStand(t)
			r := op.ready(s, t)
			// The operation stops at the request, its last lock.
			tx, err := s.sys.Begin(t.Context())
			require.NoError(t, err)
			defer tx.Rollback(ctx) //nolint:errcheck // only held a lock
			_, err = tx.Exec(t.Context(), "SELECT FROM support_access_request WHERE id = $1 FOR UPDATE", r.ID)
			require.NoError(t, err)
			done := s.started(t, func() error { return op.do(s, r) })
			s.waiters(t, 1)
			deleted := make(chan error, 1)
			go func() { deleted <- s.deleteOrg(t, s.ids.RevokeOrgSessions) }()
			s.waiters(t, 2)
			require.NoError(t, tx.Rollback(t.Context()))
			require.NoError(t, <-done)
			require.NoError(t, <-deleted)
			s.nothingOpen(t)
		})
		t.Run("deletion before "+name, func(t *testing.T) {
			s := newLossStand(t)
			r := op.ready(s, t)
			var done <-chan error
			require.NoError(t, s.deleteOrg(t, func(ctx context.Context, tx pgx.Tx, org uuid.UUID) error {
				done = s.started(t, func() error { return op.do(s, r) })
				assert.Empty(t, done, "it waits")
				return s.ids.RevokeOrgSessions(ctx, tx, org)
			}))
			require.ErrorIs(t, <-done, op.late)
			s.nothingOpen(t)
		})
	}
	t.Run("job first", func(t *testing.T) {
		s := newLossStand(t)
		r := s.active(t)
		s.timeUp(t, r)
		var done <-chan error
		s.svc.cfg.Identity = between{s.ids, func() {
			s.svc.cfg.Identity = s.ids
			done = s.started(t, func() error { return s.deleteOrg(t, s.ids.RevokeOrgSessions) })
			assert.Empty(t, done, "the deletion waits")
		}}
		require.NoError(t, s.svc.Expire(ctx))
		require.NoError(t, <-done)
		s.nothingOpen(t)
	})
	t.Run("deletion before job", func(t *testing.T) {
		s := newLossStand(t)
		r := s.active(t)
		s.timeUp(t, r)
		require.NoError(t, s.deleteOrg(t, func(ctx context.Context, tx pgx.Tx, org uuid.UUID) error {
			require.NoError(t, s.svc.Expire(ctx), "it does not wait")
			return s.ids.RevokeOrgSessions(ctx, tx, org)
		}))
		s.nothingOpen(t) // although its time was over before
		require.NoError(t, s.svc.Expire(ctx))
		s.nothingOpen(t)
	})
}

// TestOrgDeletionLockOrder: while the deletion waits for the account of a requester, for
// the organization or for the temporary membership, the rows that come later in the order
// are free.
func TestOrgDeletionLockOrder(t *testing.T) {
	s := newLossStand(t)
	r := s.active(t)
	order := []string{
		"SELECT FROM users WHERE id = (SELECT requested_by FROM support_access_request WHERE id = $1) FOR NO KEY UPDATE",
		"SELECT FROM organization WHERE id = (SELECT org_id FROM support_access_request WHERE id = $1) FOR NO KEY UPDATE",
		"SELECT FROM membership WHERE support_request_id = $1 FOR NO KEY UPDATE",
		"SELECT FROM support_access_request WHERE id = $1 FOR UPDATE",
	}
	for i, first := range order {
		tx, err := s.sys.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck // lets the deletion go on after a failure
		_, err = tx.Exec(t.Context(), first, r.ID)
		require.NoError(t, err)
		done := s.started(t, func() error { return s.deleteOrg(t, s.ids.RevokeOrgSessions) })
		require.Empty(t, done, "it waits for %s", first)
		for _, then := range order[i+1:] {
			_, err = tx.Exec(t.Context(), then+" NOWAIT", r.ID)
			require.NoError(t, err, "%s, then %s", first, then)
		}
		require.NoError(t, tx.Rollback(t.Context()))
		require.NoError(t, <-done)
		s.nothingOpen(t)
		require.NoError(t, s.lifecycle(nil).Resume(t.Context(), s.olaf(t), s.a.ID))
		r = s.active(t)
	}
}

// TestOrgDeletionLocksRequestersInOrder: the deletion locks the accounts of two requesters
// in the order of their ids, as a decision does, whoever asked first.
func TestOrgDeletionLocksRequestersInOrder(t *testing.T) {
	s := newLossStand(t)
	low, high := s.staff, s.olaf(t).UserID
	if bytes.Compare(low[:], high[:]) > 0 {
		low, high = high, low
	}
	s.waiting(t, by(high))
	s.waiting(t, by(low))
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // only held locks
	_, err = tx.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE", low)
	require.NoError(t, err)
	done := s.started(t, func() error { return s.deleteOrg(t, s.ids.RevokeOrgSessions) })
	require.Empty(t, done, "it waits")
	_, err = tx.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE NOWAIT", high)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(t.Context()))
	require.NoError(t, <-done)
	s.nothingOpen(t)
}

// lateRequest runs hook when the deletion has locked the accounts that it knows, and not
// yet the organization.
type lateRequest struct {
	*Service
	hook func()
}

func (l lateRequest) LockRequesters(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	defer l.hook()
	return l.Service.LockRequesters(ctx, tx, orgID)
}

// TestOrgDeletionRequesterBusy: a request comes just before the deletion locks the
// organization, and somebody has the account of that person. The deletion does not wait
// for the account, which would be the wrong order: it refuses with a text for the client,
// and nothing has changed.
func TestOrgDeletionRequesterBusy(t *testing.T) {
	s := newLossStand(t)
	busy, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer busy.Rollback(context.Background()) //nolint:errcheck // only held a lock
	active := s.active(t, by(s.newStaff(t, "Mia")))
	var r Request
	_, err = s.lifecycleWith(lateRequest{s.svc, func() {
		r = s.waiting(t)
		_, err := busy.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR SHARE", s.staff) // as a sign-in
		require.NoError(t, err)
	}}, s.ids.RevokeOrgSessions).DeleteByAdmin(t.Context(), s.olaf(t), s.a.ID)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	require.EqualError(t, err, "the account of a support requester is in use, try again later: unavailable")
	assert.Equal(t, orgstate.Active, one[string](t, s, "SELECT state FROM organization WHERE id = $1", s.a.ID))
	assert.Equal(t, []Request{active, r}, []Request{s.now(t, active.ID), s.now(t, r.ID)})
	require.NoError(t, busy.Rollback(t.Context()))
	require.NoError(t, s.deleteOrg(t, s.ids.RevokeOrgSessions), "control")
	s.nothingOpen(t)
}
