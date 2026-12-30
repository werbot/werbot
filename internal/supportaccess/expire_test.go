package supportaccess

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
)

// liveSession is a live session that r started, which the instance of a serves.
func (s *stand) liveSession(t *testing.T, r Request) uuid.UUID {
	t.Helper()
	return one[uuid.UUID](t, s, `INSERT INTO session (org_id, user_id, gateway_instance_id, client_ip, support_request_id)
		VALUES ($1, $2, $3, '203.0.113.7', $4) RETURNING id`, r.OrgID, r.RequestedBy, s.a.Instance, r.ID)
}

// lastEvent is the newest event of a.
func (s *stand) lastEvent(t *testing.T) event {
	t.Helper()
	all := s.events(t, &s.a.ID)
	require.NotEmpty(t, all)
	return all[len(all)-1]
}

// TestExpirePending: a request that nobody decided about in time is closed; one that
// still has time waits.
func TestExpirePending(t *testing.T) {
	s := newStand(t)
	over, waits := s.waiting(t), s.waiting(t, by(s.newStaff(t, "Olaf")))
	require.NoError(t, s.svc.Expire(t.Context()))
	require.Equal(t, statusPending, s.now(t, over.ID).Status, "control")
	s.timeUp(t, over)
	require.NoError(t, s.svc.Expire(t.Context()))
	r := s.now(t, over.ID)
	assert.Equal(t, "expired", r.Status)
	assert.Nil(t, r.DecidedBy)
	assert.Equal(t, waits, s.now(t, waits.ID))
	assert.Equal(t, event{"support_access.expire", "system", "support_access_request", over.ID.String(), nil,
		map[string]any{"support_request_id": over.ID.String(), "requester_name": s.name}}, s.lastEvent(t))
}

// TestExpireActive: an access whose time is over goes with its sign-ins and live
// sessions; one that has time goes on. A second run finds nothing to do.
func TestExpireActive(t *testing.T) {
	s := newStand(t)
	over, goesOn := s.active(t), s.active(t, by(s.newStaff(t, "Olaf")))
	s.exec(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, idp_bound)
		SELECT x.h::bytea, x.u, $1, now() + interval '1 hour', false FROM (VALUES ('x', $2::uuid), ('y', $3::uuid)) x(h, u)`, s.a.ID, s.staff, goesOn.RequestedBy)
	live, other := s.liveSession(t, over), s.liveSession(t, goesOn)
	conn, err := dbtest.LoginPool(t, s.pool).Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(t.Context(), "LISTEN "+pgnotify.SessionTerminate)
	require.NoError(t, err)

	s.timeUp(t, over)
	end := s.now(t, over.ID).ExpiresAt
	require.NoError(t, s.svc.Expire(t.Context()))
	assert.Equal(t, "ended", s.now(t, over.ID).Status)
	assert.Equal(t, end, s.now(t, over.ID).ExpiresAt, "the end does not move to the run")
	assert.Zero(t, s.members(t, over))
	assert.Equal(t, []uuid.UUID{*goesOn.RequestedBy}, one[[]uuid.UUID](t, s, "SELECT array_agg(user_id) FROM user_session WHERE org_id = $1 AND user_id <> $2", s.a.ID, s.a.Member))
	reason := func(id uuid.UUID) string {
		return one[string](t, s, "SELECT coalesce(terminate_reason, '') FROM session WHERE id = $1 AND ended_at IS NULL", id)
	}
	assert.Equal(t, []string{"support_access", ""}, []string{reason(live), reason(other)})
	soon, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	n, err := conn.Conn().WaitForNotification(soon)
	require.NoError(t, err)
	assert.Equal(t, s.a.Instance.String()+":"+live.String(), n.Payload)
	assert.Equal(t, goesOn, s.now(t, goesOn.ID))
	assert.Equal(t, 1, s.members(t, goesOn))
	assert.Equal(t, event{"support_access.end", "system", "support_access_request", over.ID.String(), nil,
		map[string]any{"support_request_id": over.ID.String(), "requester_name": s.name, "reason": "expired"}}, s.lastEvent(t))

	before := s.all(t)
	require.NoError(t, s.svc.Expire(t.Context()))
	assert.Equal(t, before, s.all(t))
}

// TestExpireEndsDisabledRequester: whoever loses the right to support others has no
// access from that moment, and the next run closes it. What was theirs stays closed
// when the right comes back. The person belongs to two organizations of their own. An
// access that the customer has disabled itself is closed as well.
func TestExpireEndsDisabledRequester(t *testing.T) {
	const disable = "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2"
	for name, c := range map[string]struct {
		lose, back, reason string
	}{
		"one membership disabled": {disable, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1 AND user_id = $2", "requester_disabled"},
		"one membership removed":  {"DELETE FROM membership WHERE org_id = $1 AND user_id = $2", "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", "requester_removed"},
		"no instance admin": {"UPDATE users SET instance_admin = false WHERE id = $2 AND $1::uuid IS NOT NULL",
			"UPDATE users SET instance_admin = true WHERE id = $2 AND $1::uuid IS NOT NULL", "requester_not_admin"},
		"disabled by the customer": {`UPDATE membership SET disabled_at = now(), disabled_reason = 'scim'
			WHERE org_id <> $1 AND user_id = $2 AND support_request_id IS NOT NULL`, "SELECT $1::uuid, $2::uuid", "scim"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", dbtest.Org(t, s.pool), s.staff)
			r, other := s.active(t), s.active(t, by(s.newStaff(t, "Olaf")))
			live := s.liveSession(t, r)
			require.NoError(t, s.svc.Expire(t.Context()))
			require.Equal(t, r, s.now(t, r.ID), "control")
			_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
			require.NoError(t, err, "control")

			s.exec(t, c.lose, s.home, s.staff)
			s.exec(t, c.back, s.home, s.staff)
			_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
			require.Error(t, err, "at once")
			require.Equal(t, statusActive, s.now(t, r.ID).Status, "until the next run")
			over := one[time.Time](t, s, "SELECT least(expires_at, disabled_at) FROM membership WHERE support_request_id = $1", r.ID)
			require.NoError(t, s.svc.Expire(t.Context()))
			got := s.now(t, r.ID)
			assert.Equal(t, "ended", got.Status)
			assert.WithinDuration(t, over, got.ExpiresAt, 0)
			assert.Zero(t, s.members(t, r))
			assert.Equal(t, "support_access", one[string](t, s, "SELECT terminate_reason FROM session WHERE id = $1", live))
			assert.Equal(t, map[string]any{"support_request_id": r.ID.String(), "requester_name": s.name, "reason": c.reason},
				s.lastEvent(t).Data)
			assert.Equal(t, other, s.now(t, other.ID))
			assert.Equal(t, 1, s.members(t, other))
		})
	}
}

// failsFor fails to end the access of user.
type failsFor struct {
	Identity
	user uuid.UUID
}

var errRemove = errors.New("remove")

func (f failsFor) RemoveSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID, requestID uuid.UUID) error {
	if err := f.Identity.RemoveSupportMember(ctx, tx, orgID, userID, requestID); err != nil || userID != f.user {
		return err
	}
	return errRemove
}

// TestExpireFailureKeepsOthers: one access that cannot be ended stays as it was and is
// told; the others end.
func TestExpireFailureKeepsOthers(t *testing.T) {
	s := newStand(t)
	bad := s.active(t)
	good := []Request{s.active(t, by(s.newStaff(t, "Olaf"))), s.active(t, by(s.newStaff(t, "Ann")))}
	s.svc.cfg.Identity = failsFor{s.ids, s.staff}
	for _, r := range append(good, bad) {
		s.timeUp(t, r)
	}
	events := len(s.events(t, &s.a.ID))
	require.ErrorIs(t, s.svc.Expire(t.Context()), errRemove)
	assert.Equal(t, statusActive, s.now(t, bad.ID).Status)
	assert.Equal(t, 1, s.members(t, bad))
	for _, r := range good {
		assert.Equal(t, "ended", s.now(t, r.ID).Status)
	}
	assert.Len(t, s.events(t, &s.a.ID), events+2)
	s.svc.cfg.Identity = s.ids
	require.NoError(t, s.svc.Expire(t.Context()))
	assert.Equal(t, "ended", s.now(t, bad.ID).Status)
}

// TestExpireTwoReplicas: two servers at once end each access once, and one does not
// wait for an access that the other is at.
func TestExpireTwoReplicas(t *testing.T) {
	s := newStand(t)
	rs := []Request{s.active(t)}
	for _, name := range []string{"Olaf", "Ann", "Eve"} {
		rs = append(rs, s.active(t, by(s.newStaff(t, name))))
	}
	for _, r := range rs {
		s.timeUp(t, r)
	}
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = tx.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE", s.staff)
	require.NoError(t, err)
	require.NoError(t, s.svc.Expire(t.Context()), "SKIP LOCKED: the other server has the account")
	assert.Equal(t, statusActive, s.now(t, rs[0].ID).Status)
	for _, r := range rs[1:] {
		assert.Equal(t, "ended", s.now(t, r.ID).Status)
	}
	require.NoError(t, tx.Rollback(t.Context()))

	for range 10 {
		r := s.active(t, by(*rs[1].RequestedBy))
		s.timeUp(t, r)
		done := make(chan error, 2)
		for range 2 {
			go func() { done <- s.svc.Expire(context.Background()) }()
		}
		require.NoError(t, errors.Join(<-done, <-done))
		assert.Equal(t, "ended", s.now(t, r.ID).Status)
	}
	perRequest := map[string]int{}
	for _, e := range s.events(t, &s.a.ID) {
		if e.Action == "support_access.end" {
			perRequest[e.TargetID]++
		}
	}
	assert.Len(t, perRequest, 14)
	for id, n := range perRequest {
		assert.Equal(t, 1, n, id)
	}
}

// TestExpireEndsSessionsLeft: a session whose start crossed the end of the access is
// asked to end by its request, whoever ended the access. Others are left alone.
func TestExpireEndsSessionsLeft(t *testing.T) {
	s := newStand(t)
	ended, goesOn := s.active(t), s.active(t, by(s.newStaff(t, "Olaf")))
	_, err := s.svc.Revoke(t.Context(), owner(s.a.ID, s.a.Owner), ended.ID)
	require.NoError(t, err)
	left, other := s.liveSession(t, ended), s.liveSession(t, goesOn)
	closed := s.liveSession(t, ended)
	s.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", closed)
	for range 2 {
		require.NoError(t, s.svc.Expire(t.Context()))
	}
	assert.Equal(t, []uuid.UUID{left}, one[[]uuid.UUID](t, s, "SELECT array_agg(id) FROM session WHERE terminate_reason = 'support_access'"))
	assert.True(t, one[bool](t, s, "SELECT terminate_requested_at IS NULL FROM session WHERE id = $1", other))
	var data map[string]any
	require.NoError(t, json.Unmarshal(one[[]byte](t, s, "SELECT data FROM audit_event WHERE action = 'session.terminate' AND target_id = $1", left.String()), &data))
	assert.Equal(t, map[string]any{"reason": "support_access", "support_request_id": ended.ID.String()}, data)
}

// TestExpireFindsLostMail: River gave up an email without the worker, which a server
// that stopped cannot tell: the request and both journals say so, once.
func TestExpireFindsLostMail(t *testing.T) {
	s := newStand(t)
	for _, state := range []string{"discarded", "cancelled"} {
		r := s.waiting(t)
		sent := s.waiting(t, by(s.newStaff(t, "Olaf")))
		s.exec(t, "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE args->>'ref' = $1", sent.ID.String())
		s.exec(t, "INSERT INTO river_job (kind, args, state, max_attempts, finalized_at) VALUES ('send_email', '{}', 'discarded', 5, now())")
		s.exec(t, "UPDATE river_job SET state = 'retryable', scheduled_at = now() + interval '1 hour' WHERE args->>'ref' = $1", r.ID.String())
		inOrg, inInstance := len(s.events(t, &s.a.ID)), len(s.events(t, nil))
		require.NoError(t, s.svc.Expire(t.Context()))
		require.Len(t, s.events(t, &s.a.ID), inOrg, "control: still on its way")
		s.exec(t, "UPDATE river_job SET state = $2::text::river_job_state, finalized_at = now() WHERE args->>'ref' = $1", r.ID.String(), state)
		for range 2 {
			require.NoError(t, s.svc.Expire(t.Context()))
		}
		assert.True(t, s.now(t, r.ID).MailFailed, state)
		assert.False(t, s.now(t, sent.ID).MailFailed)
		assert.Equal(t, []string{"support_access.notify_failed"}, actions(s.events(t, &s.a.ID)[inOrg:]))
		assert.Equal(t, []string{"instance.support_access.notify_failed"}, actions(s.events(t, nil)[inInstance:]))
		s.exec(t, "UPDATE support_access_request SET status = 'denied' WHERE status = 'pending'")
	}
}

// TestExpireBlocked: a request that somebody blocks costs the run a second, not more,
// and is told; the others end.
func TestExpireBlocked(t *testing.T) {
	s := newStand(t)
	blocked, free := s.active(t), s.active(t, by(s.newStaff(t, "Olaf")))
	s.timeUp(t, blocked)
	s.timeUp(t, free)
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // only held a lock
	_, err = tx.Exec(t.Context(), "SELECT FROM membership WHERE support_request_id = $1 FOR UPDATE", blocked.ID)
	require.NoError(t, err)
	began := time.Now()
	require.ErrorContains(t, s.svc.Expire(t.Context()), "lock timeout")
	assert.Less(t, time.Since(began), requestWait/2)
	assert.Equal(t, statusActive, s.now(t, blocked.ID).Status)
	assert.Equal(t, "ended", s.now(t, free.ID).Status)
}
