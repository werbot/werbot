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
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestEnterMSPNeedsOwner: nobody would hear of an access that starts at once without an
// enabled owner or without email. A request waits all the same.
func TestEnterMSPNeedsOwner(t *testing.T) {
	m := newMSPStand(t)
	m.setAccess(t, "standing")
	refused := func(want error) {
		t.Helper()
		before := m.all(t)
		_, err := m.svc.EnterMSP(t.Context(), m.entry())
		require.ErrorIs(t, err, want)
		assert.Equal(t, before, m.all(t))
	}
	m.svc.cfg.MailDelivery = false
	refused(ErrNoMailDelivery)
	m.svc.cfg.MailDelivery = true
	m.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND role = 'owner'", m.a.ID)
	refused(ErrNoOwner)
	m.setAccess(t, "approval")
	r := m.enter(t)
	assert.Equal(t, statusPending, r.Status)
	m.exec(t, "UPDATE support_access_request SET status = 'expired' WHERE id = $1", r.ID)
	m.exec(t, "DELETE FROM org_setting WHERE org_id = $1", m.a.ID)
	r = m.enter(t)
	assert.Equal(t, statusPending, r.Status, "no settings to read")
	m.exec(t, "UPDATE support_access_request SET status = 'expired' WHERE id = $1", r.ID)
	m.exec(t, "INSERT INTO org_setting (org_id, msp_access) VALUES ($1, 'standing')", m.a.ID)
	m.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", m.second)
	assert.Equal(t, statusActive, m.enter(t).Status, "one enabled owner is enough")
}

// TestEnterMSPRateLimited: a person enters one child at most five times an hour, requests
// as support of the installation counted.
func TestEnterMSPRateLimited(t *testing.T) {
	m := newMSPStand(t)
	m.exec(t, `INSERT INTO rate_limit (key, window_start, count)
		SELECT 'support_request:' || $1::uuid || ':' || $2::uuid, to_timestamp(floor(extract(epoch FROM now()) / 3600) * 3600) + w * interval '1 hour', 4
		FROM generate_series(0, 1) AS w`, m.staff, m.a.ID) // the test may cross into the next hour
	r := m.enter(t)
	m.exec(t, "UPDATE support_access_request SET status = 'expired' WHERE id = $1", r.ID)
	m.exec(t, "UPDATE rate_limit SET count = 5")
	before := m.all(t)
	_, err := m.svc.EnterMSP(t.Context(), m.entry())
	require.ErrorIs(t, err, ErrTooManyRequests)
	assert.Equal(t, before, m.all(t))
	m.enter(t, entryBy(m.newTech(t, "Olga", principal.RoleOwner)))
	m.enter(t, func(e *MSPEntry) { e.OrgID = m.other.ID })
}

// TestEnterMSPAfterRefusal: once an owner has denied a request of the parent or revoked an
// access of it, every admin of the parent needs an approval for 24 hours. Another end, a
// refusal of support of the installation and one in another child do not count.
func TestEnterMSPAfterRefusal(t *testing.T) {
	m := newMSPStand(t)
	olga := m.newTech(t, "Olga", principal.RoleOwner)
	m.exec(t, "UPDATE org_setting SET msp_access = 'standing'")
	boss := owner(m.a.ID, m.a.Owner)
	enters := func(why, want string) (last Request) {
		t.Helper()
		for _, user := range []uuid.UUID{m.staff, olga} {
			m.exec(t, "DELETE FROM rate_limit")
			last = m.enter(t, entryBy(user))
			assert.Equal(t, want, last.Status, why)
			assert.Equal(t, want == statusActive, last.Standing, why)
			if want == statusActive {
				_, err := m.svc.End(t.Context(), principal.Principal{UserID: user, OrgID: m.parent.ID}, last.ID)
				require.NoError(t, err)
			} else {
				m.exec(t, "UPDATE support_access_request SET status = 'expired' WHERE id = $1", last.ID)
			}
		}
		return last
	}
	enters("control", statusActive)

	inOther := m.enter(t, func(e *MSPEntry) { e.OrgID = m.other.ID })
	_, err := m.svc.Revoke(t.Context(), owner(m.other.ID, m.other.Owner), inOther.ID)
	require.NoError(t, err)
	enters("revoked in another child", statusActive)

	support := m.newStaff(t, "Sue")
	denied := m.waiting(t, by(support))
	_, err = m.svc.Deny(t.Context(), boss, denied.ID)
	require.NoError(t, err)
	running := m.active(t, by(support))
	_, err = m.svc.Revoke(t.Context(), boss, running.ID)
	require.NoError(t, err)
	enters("support of the installation refused", statusActive)

	revoked := m.enter(t)
	_, err = m.svc.Revoke(t.Context(), boss, revoked.ID)
	require.NoError(t, err)
	waits := enters("revoked", statusPending)
	assert.Equal(t, "approval", m.events(t, &m.a.ID)[len(m.events(t, &m.a.ID))-1].Data["mode"], "the event says so")
	ago := func(r Request, column, since string) {
		m.exec(t, "UPDATE support_access_request SET "+column+" = now() - $2::text::interval, started_at = started_at - interval '2 days', created_at = created_at - interval '1 day' WHERE id = $1", r.ID, since)
	}
	ago(revoked, "expires_at", "23 hours 59 minutes")
	enters("almost a day later", statusPending)
	ago(revoked, "expires_at", "24 hours")
	enters("a day later", statusActive)

	m.exec(t, "UPDATE support_access_request SET status = 'pending', expires_at = now() + interval '1 hour' WHERE id = $1", waits.ID)
	_, err = m.svc.Deny(t.Context(), boss, waits.ID)
	require.NoError(t, err)
	enters("denied", statusPending)
	ago(waits, "decided_at", "24 hours")
	enters("a day after the denial", statusActive)

	half := m.enter(t)
	m.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'revoked' WHERE support_request_id = $1", half.ID)
	require.Equal(t, statusActive, m.now(t, half.ID).Status, "control: nobody has closed it")
	r := m.enter(t, entryBy(olga))
	assert.Equal(t, statusPending, r.Status, "revoked, not closed yet")
	assert.Equal(t, statusPending, m.enter(t).Status, "the same person, whose entry closes it")
	assert.Equal(t, statusRevoked, m.now(t, half.ID).Status)
}

// TestApproveMSPRequest: the approval asks for the role in the parent as it is then. The
// right of an instance admin does not stand for it, nor the other way round.
func TestApproveMSPRequest(t *testing.T) {
	m := newMSPStand(t)
	boss := owner(m.a.ID, m.a.Owner)
	r := m.enter(t)
	refused := func(want error, text string) {
		t.Helper()
		before := m.all(t)
		_, err := m.svc.Approve(t.Context(), boss, r.ID)
		require.ErrorIs(t, err, want)
		assert.EqualError(t, err, text+": failed precondition")
		assert.Equal(t, before, m.all(t))
		assert.Equal(t, statusPending, m.now(t, r.ID).Status)
	}
	const lost = "requester is no longer an admin of the parent organization"
	m.exec(t, "UPDATE membership SET role = 'member' WHERE user_id = $1", m.staff)
	refused(ErrNotParentAdmin, lost)
	m.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", m.staff)
	refused(ErrNotParentAdmin, lost)
	m.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", m.staff)
	m.exec(t, "UPDATE membership SET role = 'owner' WHERE user_id = $1", m.staff)
	m.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", m.staff)
	refused(ErrNoMFAFactor, "mfa factor required for support access")
	m.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", m.staff)
	m.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", m.staff)
	_, err := m.svc.Approve(t.Context(), boss, r.ID)
	require.ErrorIs(t, err, ErrNoOwnOrg)
	m.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", m.staff)
	_, err = m.svc.Approve(t.Context(), boss, r.ID)
	require.NoError(t, err, "control: an owner of the parent by now")

	olga := m.newTech(t, "Olga", principal.RoleOwner)
	asSupport := m.waiting(t, by(olga))
	_, err = m.svc.Approve(t.Context(), boss, asSupport.ID)
	require.ErrorIs(t, err, ErrNotAdmin, "a request as support of the installation")
}

// TestMSPDenialKeepsEmergency: a denial of the parent does not close the emergency access
// of support, and one of support still does.
func TestMSPDenialKeepsEmergency(t *testing.T) {
	m := newMSPStand(t)
	support := m.newStaff(t, "Sue")
	_, err := m.svc.Deny(t.Context(), owner(m.a.ID, m.a.Owner), m.enter(t).ID)
	require.NoError(t, err)
	other := m.newStaff(t, "Olaf")
	r, err := m.create(m.ask(by(support), emergency))
	require.NoError(t, err)
	m.exec(t, "DELETE FROM membership WHERE support_request_id = $1", r.ID)
	m.exec(t, "DELETE FROM support_access_request WHERE id = $1", r.ID)
	m.denied(t, support)
	_, err = m.create(m.ask(by(other), emergency))
	require.ErrorIs(t, err, ErrEmergencyDenied, "control")
}

// TestEnterMSPWaits: an entry that meets a change of the role in the parent or of the
// setting waits for it and goes by what it wrote.
func TestEnterMSPWaits(t *testing.T) {
	meets := func(t *testing.T, change string, args func(*mspStand) []any) (r Request, err error) {
		t.Helper()
		m := newMSPStand(t)
		m.setAccess(t, "standing")
		var done <-chan error
		require.NoError(t, m.system(func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), change, args(m)...); err != nil {
				return err
			}
			done = m.started(t, func() (err error) {
				r, err = m.svc.EnterMSP(context.Background(), m.entry())
				return err
			})
			assert.Empty(t, done, "the entry waits")
			return nil
		}))
		return r, <-done
	}
	_, err := meets(t, "UPDATE membership SET role = 'member' WHERE org_id = $1 AND user_id = $2", func(m *mspStand) []any { return []any{m.parent.ID, m.staff} })
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	r, err := meets(t, "UPDATE org_setting SET msp_access = 'approval' WHERE org_id = $1", func(m *mspStand) []any { return []any{m.a.ID} })
	require.NoError(t, err)
	assert.Equal(t, statusPending, r.Status)
}

// TestMSPDemotedAfterEntry: a role that is lost after the entry ends the access at once.
func TestMSPDemotedAfterEntry(t *testing.T) {
	m := newMSPStand(t)
	m.setAccess(t, "standing")
	r := m.enter(t)
	require.NoError(t, m.switches(t, r), "control")
	m.exec(t, "UPDATE membership SET role = 'member' WHERE org_id = $1 AND user_id = $2", m.parent.ID, m.staff)
	assert.Zero(t, m.letIn(t, r))
	require.Error(t, m.switches(t, r))
	require.NoError(t, m.svc.Expire(t.Context()))
	assert.Equal(t, statusEnded, m.now(t, r.ID).Status)
	events := m.events(t, &m.a.ID)
	assert.Equal(t, m.mspEvent("support_access.end", "standing", r, nil, map[string]any{"reason": "requester_not_admin"}), events[len(events)-1])
	m.exec(t, "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2", m.parent.ID, m.staff)
	assert.WithinDuration(t, time.Now().Add(time.Hour), m.enter(t).ExpiresAt, time.Minute, "no owner has ended it")
}
