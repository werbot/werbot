package supportaccess

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const manySessions = 20000

// overWithMany is an access of staff to a whose time is over, with manySessions live ones.
func (s *stand) overWithMany(t *testing.T) Request {
	t.Helper()
	r := s.active(t)
	s.exec(t, `INSERT INTO session (org_id, user_id, gateway_instance_id, client_ip, support_request_id)
		SELECT $1, $2, $3, '203.0.113.7', $4 FROM generate_series(1, $5::int)`, r.OrgID, r.RequestedBy, s.a.Instance, r.ID, manySessions)
	s.timeUp(t, r)
	return r
}

// notAsked is how many live sessions of r nobody has asked to end.
func (s *stand) notAsked(t *testing.T, r Request) int {
	t.Helper()
	return one[int](t, s, "SELECT count(*) FROM session WHERE support_request_id = $1 AND terminate_requested_at IS NULL", r.ID)
}

// othersDue are requests of other people that a run closes: one that nobody decided about
// in time, and an access in another organization that has a live session.
func (s *stand) othersDue(t *testing.T) (due []Request) {
	t.Helper()
	c := dbtest.NewTenant(t, s.pool, "c")
	due = []Request{s.waiting(t, by(s.newStaff(t, "Olaf"))), s.active(t, by(s.newStaff(t, "Ann")), func(in *NewRequest) { in.OrgID = c.ID })}
	s.liveSession(t, due[1])
	for _, r := range due {
		s.timeUp(t, r)
	}
	return due
}

// TestExpireManySessions: one run ends an access with very many live sessions, a portion
// in each transaction, and closes what is due of others.
func TestExpireManySessions(t *testing.T) {
	s := newStand(t)
	r, others := s.overWithMany(t), s.othersDue(t)
	require.Equal(t, manySessions, s.notAsked(t, r), "control")
	require.NoError(t, s.svc.Expire(t.Context()))
	assert.Equal(t, "ended", s.now(t, r.ID).Status)
	assert.Zero(t, s.members(t, r))
	assert.Zero(t, s.notAsked(t, r))
	const events = "FROM audit_event WHERE action = 'session.terminate' AND data->>'support_request_id' = $1"
	assert.Equal(t, manySessions, one[int](t, s, "SELECT count(DISTINCT target_id) "+events, r.ID.String()))
	assert.Equal(t, manySessions, one[int](t, s, "SELECT count(*) "+events, r.ID.String()))
	assert.LessOrEqual(t, one[int](t, s, "SELECT max(n) FROM (SELECT count(*) AS n "+events+" GROUP BY xid) x", r.ID.String()), manySessions/10, "in one transaction")
	assert.Equal(t, []string{"expired", "ended"}, []string{s.now(t, others[0].ID).Status, s.now(t, others[1].ID).Status})
	assert.Zero(t, s.notAsked(t, others[1]))
}

// inPortions are sessions of which the access id has more after the first portion. again
// is called before the second one.
type inPortions struct {
	Sessions
	id    uuid.UUID
	calls int
	again func()
}

func (p *inPortions) TerminateSupportSessions(ctx context.Context, tx pgx.Tx, orgID, requestID uuid.UUID, reason string) (bool, error) {
	if requestID == p.id {
		if p.calls++; p.calls == 1 {
			return true, nil
		}
		p.again()
	}
	return p.Sessions.TerminateSupportSessions(ctx, tx, orgID, requestID, reason)
}

// TestExpireTakesTurns: before the second portion of an access all others had their turn,
// whichever of them comes first: the order is another one each time.
func TestExpireTakesTurns(t *testing.T) {
	for range 5 {
		s := newStand(t)
		many, others := s.active(t), s.othersDue(t)
		s.timeUp(t, many)
		statuses := func() []string { return []string{s.now(t, others[0].ID).Status, s.now(t, others[1].ID).Status} }
		var then []string
		p := &inPortions{Sessions: s.svc.cfg.Sessions, id: many.ID, again: func() { then = statuses() }}
		s.svc.cfg.Sessions = p
		require.Equal(t, []string{statusPending, statusActive}, statuses(), "control")
		require.NoError(t, s.svc.Expire(t.Context()))
		assert.Equal(t, []string{"expired", "ended"}, then)
		assert.Equal(t, 2, p.calls)
		assert.Equal(t, "ended", s.now(t, many.ID).Status)
	}
}

// TestNewRequestAfterManySessions: a new request of the person closes the old access
// first, in portions: its own transaction has two seconds (decideWait).
func TestNewRequestAfterManySessions(t *testing.T) {
	s := newStand(t)
	old := s.overWithMany(t)
	began := time.Now()
	r, err := s.svc.RequestAccess(s.as(s.staff), s.ask())
	took := time.Since(began)
	require.NoError(t, err)
	assert.Equal(t, statusPending, r.Status)
	assert.Equal(t, "ended", s.now(t, old.ID).Status)
	assert.Zero(t, s.notAsked(t, old))
	assert.Less(t, took, 5*time.Second)
	assert.LessOrEqual(t, one[int](t, s, "SELECT max(n) FROM (SELECT count(*) AS n FROM audit_event WHERE action = 'session.terminate' GROUP BY xid) x"), manySessions/10, "in one transaction")
}
