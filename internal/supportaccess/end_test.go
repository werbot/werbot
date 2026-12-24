package supportaccess

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestEnd: a person ends the own access, also one who is no instance admin any more
// and has no second factor. Nobody else does.
func TestEnd(t *testing.T) {
	s := newStand(t)
	r := s.active(t)
	other, run := s.newStaff(t, "Olaf"), uuid.New()
	refuse := func(want error, p principal.Principal) {
		t.Helper()
		before := s.all(t)
		_, err := s.svc.End(t.Context(), p, r.ID)
		require.ErrorIs(t, err, want)
		assert.Equal(t, before, s.all(t))
		assert.Equal(t, r, s.now(t, r.ID))
	}
	refuse(apperr.ErrNotFound, principal.Principal{UserID: other, OrgID: s.home, Role: principal.RoleOwner, InstanceAdmin: true})
	refuse(apperr.ErrNotFound, owner(s.a.ID, s.a.Owner))
	refuse(apperr.ErrNotFound, principal.Principal{})
	refuse(apperr.ErrPermissionDenied, principal.Principal{UserID: s.staff, RunID: &run})

	s.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", s.staff)
	s.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", s.staff)
	inInstance := len(s.events(t, nil))
	got, err := s.svc.End(t.Context(), principal.Principal{UserID: s.staff, OrgID: s.home, Role: principal.RoleMember}, r.ID)
	require.NoError(t, err)
	assert.Equal(t, s.now(t, r.ID), got)
	assert.Equal(t, "ended", got.Status)
	assert.False(t, one[bool](t, s, "SELECT expires_at > now() FROM support_access_request WHERE id = $1", r.ID))
	assert.Zero(t, s.members(t, r))
	id, events := r.ID.String(), s.events(t, &s.a.ID)
	assert.Equal(t, event{"support_access.end", "user", "support_access_request", id, &s.staff,
		map[string]any{"support_request_id": id, "requester_name": s.name, "reason": "ended", "access_lost": "requester_not_admin"}}, events[len(events)-1])
	assert.Equal(t, []event{{"instance.support_access.end", "user", "support_access_request", id, &s.staff,
		map[string]any{"support_request_id": id, "org_id": s.a.ID.String(), "reason": "ended", "access_lost": "requester_not_admin"}}}, s.events(t, nil)[inInstance:])
	r = got
	refuse(ErrNotActive, principal.Principal{UserID: s.staff})
}

// TestEndTakesBack: a person takes back the own request that waits. Both journals say
// that it was the person: no owner and not the time. The emails stay as they were, and
// an emergency access is possible then.
func TestEndTakesBack(t *testing.T) {
	s := newStand(t)
	r, other := s.waiting(t), s.newStaff(t, "Olaf")
	_, err := s.create(s.ask(emergency))
	require.ErrorIs(t, err, ErrOpenRequest, "control: it stands in the way")
	before := s.all(t)
	for _, p := range []principal.Principal{{UserID: other, InstanceAdmin: true}, owner(s.a.ID, s.a.Owner)} {
		_, err = s.svc.End(t.Context(), p, r.ID)
		require.ErrorIs(t, err, apperr.ErrNotFound)
	}
	require.Equal(t, before, s.all(t))
	require.Equal(t, statusPending, s.now(t, r.ID).Status)

	mails, inOrg, inInstance := s.mails(t), len(s.events(t, &s.a.ID)), len(s.events(t, nil))
	got, err := s.svc.End(t.Context(), principal.Principal{UserID: s.staff, OrgID: s.home}, r.ID)
	require.NoError(t, err)
	assert.Equal(t, s.now(t, r.ID), got)
	assert.Equal(t, "expired", got.Status)
	assert.Nil(t, got.DecidedBy)
	assert.Nil(t, got.DecidedAt)
	assert.True(t, got.ExpiresAt.Before(r.ExpiresAt))
	id := r.ID.String()
	assert.Equal(t, []event{{"support_access.withdraw", "user", "support_access_request", id, &s.staff,
		map[string]any{"support_request_id": id, "requester_name": s.name}}}, s.events(t, &s.a.ID)[inOrg:])
	assert.Equal(t, []event{{"instance.support_access.withdraw", "user", "support_access_request", id, &s.staff,
		map[string]any{"support_request_id": id, "org_id": s.a.ID.String()}}}, s.events(t, nil)[inInstance:])
	assert.Equal(t, mails, s.mails(t))
	_, err = s.svc.Approve(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.ErrorIs(t, err, ErrNotPending)
	_, err = s.create(s.ask(emergency))
	require.NoError(t, err)
}

// counted counts the ends of memberships.
type counted struct {
	Identity
	removed atomic.Int32
}

func (c *counted) RemoveSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID, requestID uuid.UUID) error {
	c.removed.Add(1)
	return c.Identity.RemoveSupportMember(ctx, tx, orgID, userID, requestID)
}

// TestRevokeEndRace: of an owner, the person and the job that end one access at the
// same moment one does it, once.
func TestRevokeEndRace(t *testing.T) {
	s := newStand(t)
	for range 20 {
		r := s.active(t)
		ids := &counted{Identity: s.ids}
		s.svc.cfg.Identity = ids
		ends := func() int { return len(s.events(t, &s.a.ID)) }
		before := ends()
		results := make(chan error, 2)
		go func() { _, err := s.svc.Revoke(context.Background(), owner(s.a.ID, s.a.Owner), r.ID); results <- err }()
		go func() {
			_, err := s.svc.End(context.Background(), principal.Principal{UserID: s.staff}, r.ID)
			results <- err
		}()
		one, two := <-results, <-results
		if one != nil {
			one, two = two, one
		}
		require.NoError(t, one)
		if two != nil { // nil: the person cleaned up between the steps of the owner
			require.ErrorIs(t, two, ErrNotActive)
		}
		require.EqualValues(t, 1, ids.removed.Load())
		require.Equal(t, before+1, ends())
		s.svc.cfg.Identity = s.ids
	}
}

// TestAccountDeletedEndsAccess: before the account goes, its access ends and its
// request in another organization expires: no owner has denied it. The history keeps the name, not the
// address. Whoever holds the organization does not hold that up.
func TestAccountDeletedEndsAccess(t *testing.T) {
	s := newStand(t)
	olaf := s.newStaff(t, "Olaf")
	c := dbtest.NewTenant(t, s.pool, "c")
	inC := func(in *NewRequest) { in.OrgID = c.ID }
	active, pending, foreign := s.active(t), s.waiting(t, inC), s.active(t, by(olaf))
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // only held a lock
	_, err = tx.Exec(t.Context(), "SELECT FROM organization WHERE id = ANY($1) FOR NO KEY UPDATE", []uuid.UUID{s.a.ID, c.ID})
	require.NoError(t, err)

	require.NoError(t, s.system(func(tx pgx.Tx) error {
		_, err := s.ids.DeleteUser(t.Context(), tx, one[string](t, s, "SELECT email FROM users WHERE id = $1", s.staff))
		return err
	}))
	for id, want := range map[uuid.UUID]string{active.ID: "ended", pending.ID: "expired"} {
		r := s.now(t, id)
		assert.Equal(t, []any{want, s.name, "", (*uuid.UUID)(nil), (*uuid.UUID)(nil)}, []any{r.Status, r.RequesterName, r.RequesterEmail, r.RequestedBy, r.DecidedBy})
	}
	assert.Equal(t, foreign, s.now(t, foreign.ID))
	assert.Equal(t, 1, s.members(t, foreign))
	last := func(org uuid.UUID, r Request, verb string) {
		t.Helper()
		var got []event
		for _, e := range s.events(t, &org) {
			if e.TargetID == r.ID.String() {
				got = append(got, e)
			}
		}
		assert.Equal(t, event{"support_access." + verb, "system", "support_access_request", r.ID.String(), nil,
			map[string]any{"support_request_id": r.ID.String(), "requester_name": s.name, "reason": "account_deleted"}}, got[len(got)-1])
	}
	last(s.a.ID, active, "end")
	last(c.ID, pending, "expire")
}
