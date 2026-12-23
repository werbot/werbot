package supportaccess

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestCreateEmergency: the access is there at once, for the time asked, and every
// owner hears of it; when the transaction is rolled back nothing is left.
func TestCreateEmergency(t *testing.T) {
	s := newStand(t)
	before := s.all(t)
	stop := errors.New("stop")
	require.ErrorIs(t, s.system(func(tx pgx.Tx) error {
		_, err := s.svc.Create(t.Context(), tx, s.ask(emergency))
		return errors.Join(err, stop)
	}), stop)
	before.inChannel++ // the recorder is no part of the transaction
	require.Equal(t, before, s.all(t))
	s.channels.events = nil

	s.exec(t, "UPDATE org_setting SET support_emergency_access = 'disabled' WHERE org_id = $1", s.a.ID)
	_, err := s.create(s.ask(emergency))
	require.ErrorIs(t, err, ErrEmergencyDisabled)
	assert.EqualError(t, err, "emergency support access is disabled: failed precondition")
	before.inChannel--
	require.Equal(t, before, s.all(t))
	s.exec(t, "DELETE FROM org_setting WHERE org_id = $1", s.a.ID)
	_, err = s.create(s.ask(emergency))
	require.ErrorIs(t, err, ErrEmergencyDisabled, "no settings to read")
	s.exec(t, "INSERT INTO org_setting (org_id) VALUES ($1)", s.a.ID)

	r, err := s.svc.RequestAccess(s.as(s.staff), s.ask(emergency))
	require.NoError(t, err)
	assert.Equal(t, "active", r.Status)
	assert.Equal(t, s.a.Name, r.OrgName)
	require.NotNil(t, r.StartedAt)
	assert.Equal(t, r.StartedAt.Add(30*time.Minute), r.ExpiresAt)
	assert.Equal(t, 1, one[int](t, s, `SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND role = 'admin'
		AND expires_at = $3 AND support_request_id = $4 AND disabled_at IS NULL`, s.a.ID, s.staff, r.ExpiresAt, r.ID))

	ends := r.ExpiresAt.UTC().Format(time.RFC3339Nano)
	id := r.ID.String()
	assert.Equal(t, []event{
		{"support_access.emergency", "user", "support_access_request", id, &s.staff, map[string]any{"support_request_id": id,
			"requester_name": s.name, "role": "admin", "duration": "30m0s", "ticket": "SUP-42", "reason": reason}},
		{"support_access.start", "system", "support_access_request", id, nil, map[string]any{"support_request_id": id,
			"requester_name": s.name, "user_id": s.staff.String(), "role": "admin", "expires_at": ends, "reason": reason}},
	}, s.events(t, &s.a.ID))
	assert.Equal(t, []string{"instance.support_access.emergency"}, actions(s.events(t, nil)))
	assert.Zero(t, one[int](t, s, "SELECT count(*) FROM usage_daily WHERE subject_id = $1", s.staff))
	mails := s.mails(t)
	require.Len(t, mails, 2)
	for _, m := range mails {
		assert.Equal(t, "support_access_emergency", m.Template)
		assert.Equal(t, &r.ID, m.Ref)
		assert.Equal(t, r.ExpiresAt.UTC().Format(time.RFC3339), m.Data["expires_at"])
	}
	assert.Equal(t, "Emergency support access", s.channels.events[0].Title)
	assert.Equal(t, s.name+" started emergency admin access until "+mails[0].Data["expires_at"]+". Reason: "+reason+" Ticket: SUP-42", s.channels.events[0].Text)
	s.noAddress(t)
}

// TestEmergencyOncePerDay: 24 hours pass from the start of the last emergency access
// to the next one, whoever asks and however the last one ended. A normal request has
// no such limit, and another organization has its own.
func TestEmergencyOncePerDay(t *testing.T) {
	s := newStand(t)
	other := s.newStaff(t, "Olaf")
	r, err := s.create(s.ask(emergency))
	require.NoError(t, err)
	refused := func(user uuid.UUID, why string) {
		t.Helper()
		before := s.all(t)
		_, err := s.create(s.ask(by(user), emergency))
		require.ErrorIs(t, err, ErrEmergencyUsed, why)
		assert.EqualError(t, err, "possible again at "+s.nextEmergency(t, "started_at", r.ID)+
			": emergency support access was already used in the last 24 hours: failed precondition")
		assert.Equal(t, before, s.all(t))
	}
	refused(other, "active")
	refused(s.staff, "the same person")
	c := dbtest.NewTenant(t, s.pool, "c")
	_, err = s.create(s.ask(by(other), emergency, func(in *NewRequest) { in.OrgID = c.ID }))
	require.NoError(t, err, "another organization")

	for _, status := range []string{"ended", "revoked"} {
		s.exec(t, `WITH m AS (DELETE FROM membership WHERE support_request_id = $1)
			UPDATE support_access_request SET status = $2, expires_at = started_at, started_at = now() - interval '23 hours 59 minutes' WHERE id = $1`, r.ID, status)
		refused(other, status)
		refused(s.staff, status)
	}
	normal, err := s.create(s.ask(by(other)))
	require.NoError(t, err, "a normal request")
	s.exec(t, "UPDATE support_access_request SET status = 'denied' WHERE id = $1", normal.ID)
	s.exec(t, "UPDATE support_access_request SET started_at = now() - interval '24 hours' WHERE id = $1", r.ID)
	_, err = s.create(s.ask(by(other), emergency))
	assert.NoError(t, err, "24 hours after the start")
}

// nextEmergency is 24 hours after the time in column of the request, in full seconds.
func (s *stand) nextEmergency(t *testing.T, column string, request uuid.UUID) string {
	t.Helper()
	at := one[time.Time](t, s, "SELECT "+column+" FROM support_access_request WHERE id = $1", request)
	return at.UTC().Add(24*time.Hour + time.Second).Format(time.RFC3339)
}

// TestEmergencyOfDeletedAccount: the emergency access of an account that is deleted
// counts for the others.
func TestEmergencyOfDeletedAccount(t *testing.T) {
	s := newStand(t)
	other := s.newStaff(t, "Olaf")
	s.endAccounts(s.closeAll)
	_, err := s.create(s.ask(emergency))
	require.NoError(t, err)
	address := s.emailOf(t, s.staff)
	require.NoError(t, s.system(func(tx pgx.Tx) error { _, err := s.ids.DeleteUser(t.Context(), tx, address); return err }))
	_, err = s.create(s.ask(by(other), emergency))
	require.ErrorIs(t, err, ErrEmergencyUsed)
}

// TestEmergencyTwoAdmins: of two admins at the same moment one gets the access, also
// when that one is revoked at once.
func TestEmergencyTwoAdmins(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		s := newStand(t)
		other := s.newStaff(t, "Olaf")
		var done <-chan error
		require.NoError(t, s.system(func(tx pgx.Tx) error {
			r, err := s.svc.Create(t.Context(), tx, s.ask(emergency))
			if err != nil {
				return err
			}
			if revoked {
				if err := s.ids.RemoveSupportMember(t.Context(), tx, s.a.ID, s.staff, r.ID); err != nil {
					return err
				}
				if _, err := tx.Exec(t.Context(), "UPDATE support_access_request SET status = 'revoked' WHERE id = $1", r.ID); err != nil {
					return err
				}
			}
			done = s.started(t, func() error { _, err := s.svc.RequestAccess(s.as(other), s.ask(emergency)); return err })
			require.Empty(t, done, "the second one waits")
			return nil
		}))
		assert.ErrorIs(t, <-done, ErrEmergencyUsed)
		assert.Equal(t, 1, one[int](t, s, "SELECT count(*) FROM support_access_request WHERE org_id = $1", s.a.ID))
		assert.Len(t, s.mails(t), 2, "one email to each owner")
	}
}

// TestEmergencyRace is TestEmergencyTwoAdmins without an order.
func TestEmergencyRace(t *testing.T) {
	s := newStand(t)
	other := s.newStaff(t, "Olaf")
	for range 10 {
		c := dbtest.NewTenant(t, s.pool, "c")
		results := make(chan error, 2)
		for _, user := range []uuid.UUID{s.staff, other} {
			go func() {
				_, err := s.create(s.ask(by(user), emergency, func(in *NewRequest) { in.OrgID = c.ID }))
				results <- err
			}()
		}
		one, two := <-results, <-results
		if one != nil {
			one, two = two, one
		}
		require.NoError(t, one)
		require.ErrorIs(t, two, ErrEmergencyUsed)
	}
}

// TestEmergencyNeedsReachableOwner: nobody would hear of the access. A normal request
// waits all the same.
func TestEmergencyNeedsReachableOwner(t *testing.T) {
	s := newStand(t)
	refused := func(want error, text string) {
		t.Helper()
		before := s.all(t)
		_, err := s.create(s.ask(emergency))
		require.ErrorIs(t, err, want)
		assert.EqualError(t, err, text+": failed precondition")
		assert.Equal(t, before, s.all(t))
	}
	s.svc.cfg.MailDelivery = false
	refused(ErrNoMailDelivery, "email delivery is not configured")
	r, err := s.create(s.ask())
	require.NoError(t, err)
	s.exec(t, "UPDATE support_access_request SET status = 'denied' WHERE id = $1", r.ID)

	s.svc.cfg.MailDelivery = true
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND role = 'owner'", s.a.ID)
	refused(ErrNoOwner, "no enabled owner to notify")
	mails := len(s.mails(t))
	r, err = s.create(s.ask())
	require.NoError(t, err)
	assert.Len(t, s.mails(t), mails)
	s.exec(t, "UPDATE support_access_request SET status = 'denied' WHERE id = $1", r.ID)

	s.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", s.second)
	_, err = s.create(s.ask(emergency))
	require.NoError(t, err, "one enabled owner is enough")
	assert.Equal(t, s.emailOf(t, s.second), s.mails(t)[mails].To)
}

// otherRole gives the membership another role than the request has.
type otherRole struct{ Identity }

func (o otherRole) AddSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, _ string, ends time.Time, request uuid.UUID) error {
	return o.Identity.AddSupportMember(ctx, tx, orgID, userID, principal.RoleMember, ends, request)
}

// TestCommitRefuses: the database refuses a membership at the commit: the caller gets
// the error, and there is no access, email or event.
func TestCommitRefuses(t *testing.T) {
	s := newStand(t)
	before := s.all(t)
	before.inChannel++ // the recorder is no part of the transaction
	s.svc.cfg.Identity = otherRole{s.ids}
	r, err := s.svc.RequestAccess(s.as(s.staff), s.ask(emergency))
	require.ErrorContains(t, err, "23503")
	assert.Zero(t, r)
	assert.Equal(t, before, s.all(t))
}
