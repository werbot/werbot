package supportaccess

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestGrant: a request that waits becomes an access with the role and the time given,
// from now; anything else is not pending. The limit of people does not count it.
func TestGrant(t *testing.T) {
	s := newStand(t)
	s.exec(t, `INSERT INTO org_limit (org_id, "limit", value, set_by) VALUES ($1, 'active_humans', 0, 'test')`, s.a.ID)
	r, err := s.create(s.ask())
	require.NoError(t, err)
	other := s.newStaff(t, "Olaf")
	grant := func(org, user, id uuid.UUID, role string, d time.Duration) (ends time.Time, err error) {
		err = s.system(func(tx pgx.Tx) error {
			ends, err = s.svc.Grant(t.Context(), tx, org, user, role, d, reason, id)
			return err
		})
		return ends, err
	}
	before := s.all(t)
	refuse := func(want error, org, user, id uuid.UUID, role string, d time.Duration) {
		t.Helper()
		_, err := grant(org, user, id, role, d)
		require.ErrorIs(t, err, want)
		require.Equal(t, before, s.all(t))
	}
	refuse(ErrNotPending, s.b.ID, s.staff, r.ID, "admin", time.Hour)
	refuse(ErrNotPending, s.a.ID, other, r.ID, "admin", time.Hour)
	refuse(ErrNotPending, s.a.ID, s.staff, uuid.New(), "admin", time.Hour)
	refuse(apperr.ErrInvalidArgument, s.a.ID, s.staff, r.ID, "admin", 5*time.Hour)
	refuse(apperr.ErrInvalidArgument, s.a.ID, s.staff, r.ID, "owner", time.Hour)
	s.exec(t, "UPDATE support_access_request SET expires_at = now() - interval '1 second' WHERE id = $1", r.ID)
	refuse(ErrNotPending, s.a.ID, s.staff, r.ID, "admin", time.Hour)
	s.exec(t, "UPDATE support_access_request SET expires_at = now() + interval '1 minute' WHERE id = $1", r.ID)

	ends, err := grant(s.a.ID, s.staff, r.ID, principal.RoleMember, 2*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, one[int](t, s, `SELECT count(*) FROM support_access_request r JOIN membership m ON m.support_request_id = r.id
		WHERE r.id = $1 AND r.status = 'active' AND r.role = 'member' AND r.duration = '2 hours' AND r.started_at + r.duration = r.expires_at
			AND r.expires_at = $2 AND r.decided_at = r.started_at AND m.expires_at = $2 AND m.role = 'member' AND m.user_id = $3`, r.ID, ends, s.staff))
	assert.Equal(t, []string{"support_access.request", "support_access.start"}, actions(s.events(t, &s.a.ID)))
	start := s.events(t, &s.a.ID)[1]
	assert.Equal(t, "system", start.Kind)
	assert.Equal(t, reason, start.Data["reason"])
	before = s.all(t)
	refuse(ErrNotPending, s.a.ID, s.staff, r.ID, "admin", time.Hour)
}

// TestGrantToMember: who joined the organization since the request stays a regular
// member.
func TestGrantToMember(t *testing.T) {
	s := newStand(t)
	r, err := s.create(s.ask())
	require.NoError(t, err)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.a.ID, s.staff)
	before := s.all(t)
	err = s.grant(r)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, ErrAlreadyMember.Error())
	assert.Equal(t, before, s.all(t))
}

// TestCreateClosesExpired: what has run out, but nobody has closed yet, does not keep
// the person from asking again. An access ends with its membership and sign-ins.
func TestCreateClosesExpired(t *testing.T) {
	s := newStand(t)
	c := dbtest.NewTenant(t, s.pool, "c")
	elsewhere, err := s.create(s.ask(func(in *NewRequest) { in.OrgID = c.ID }))
	require.NoError(t, err)
	s.exec(t, "UPDATE support_access_request SET expires_at = now() WHERE id = $1", elsewhere.ID)
	first, err := s.create(s.ask())
	require.NoError(t, err)
	require.NoError(t, s.grant(first))
	s.exec(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, idp_bound)
		VALUES ('x', $1, $2, now() + interval '1 hour', false), ('y', $1, $3, now() + interval '1 hour', false)`, s.staff, s.a.ID, s.home)
	_, err = s.create(s.ask())
	require.ErrorIs(t, err, ErrOpenRequest, "control: it goes on")

	s.exec(t, `WITH m AS (UPDATE membership SET expires_at = now() - interval '1 second' WHERE support_request_id = $1)
		UPDATE support_access_request SET expires_at = now() - interval '1 second' WHERE id = $1`, first.ID)
	second, err := s.create(s.ask())
	require.NoError(t, err)
	status := func(id uuid.UUID) string {
		return one[string](t, s, "SELECT status FROM support_access_request WHERE id = $1", id)
	}
	assert.Equal(t, "ended", status(first.ID))
	assert.Zero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, s.staff))
	assert.Equal(t, []uuid.UUID{s.home}, one[[]uuid.UUID](t, s, "SELECT array_agg(org_id) FROM user_session WHERE user_id = $1", s.staff))

	s.exec(t, "UPDATE support_access_request SET expires_at = now() WHERE id = $1", second.ID)
	third, err := s.create(s.ask(emergency))
	require.NoError(t, err)
	assert.Equal(t, "expired", status(second.ID))
	assert.Equal(t, "active", status(third.ID))
	events := s.events(t, &s.a.ID)
	assert.Equal(t, []string{"support_access.request", "support_access.start", "support_access.end", "support_access.request",
		"support_access.expire", "support_access.emergency", "support_access.start"}, actions(events))
	assert.Equal(t, map[string]any{"support_request_id": first.ID.String(), "requester_name": s.name, "reason": "expired"}, events[2].Data)
	for i, id := range []uuid.UUID{first.ID, first.ID, first.ID, second.ID, second.ID, third.ID, third.ID} {
		assert.Equal(t, id.String(), events[i].TargetID, i)
		assert.Equal(t, id.String(), events[i].Data["support_request_id"], i)
	}
	assert.Equal(t, "pending", status(elsewhere.ID), "that of another organization is for the job")
	assert.Equal(t, "system", events[2].Kind)
}

// deniesMeanwhile lets somebody deny the request after start has looked at it.
type deniesMeanwhile struct {
	Identity
	deny func()
}

func (d deniesMeanwhile) AddSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, role string, ends time.Time, request uuid.UUID) error {
	d.deny()
	return d.Identity.AddSupportMember(ctx, tx, orgID, userID, role, ends, request)
}

// TestGrantDeniedMeanwhile: a decision between the look at the request and its start
// wins.
func TestGrantDeniedMeanwhile(t *testing.T) {
	s := newStand(t)
	r, err := s.create(s.ask())
	require.NoError(t, err)
	s.svc.cfg.Identity = deniesMeanwhile{s.ids, func() {
		s.exec(t, "UPDATE support_access_request SET status = 'denied' WHERE id = $1", r.ID)
	}}
	before := s.all(t)
	require.ErrorIs(t, s.grant(r), ErrNotPending)
	assert.Equal(t, before, s.all(t))
}
