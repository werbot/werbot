package supportaccess

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// detach is the detachment of org from its parent by whoever runs the server.
func (m *mspStand) detach(org uuid.UUID) error {
	_, err := m.lifecycle(nil).Detach(context.Background(), org)
	return err
}

// mspOpen is how many entries of a parent are open in organizations without one.
func (m *mspStand) mspOpen(t *testing.T) int {
	t.Helper()
	return one[int](t, m.stand, `SELECT count(*) FROM support_access_request r JOIN organization o ON o.id = r.org_id
		WHERE o.parent_id IS NULL AND r.msp_name <> '' AND (r.status IN ('pending', 'active')
			OR EXISTS (SELECT 1 FROM membership m WHERE m.support_request_id = r.id AND m.disabled_at IS NULL))`)
}

// TestDetachEndsOnlyMSPAccess: when the child is detached, the access of an admin of the
// parent ends and the request that waits expires. Both journals name the former parent, and
// the live session is asked to end. Support of the installation goes on, and so does the
// access to the other child. Nobody of the parent enters any more.
func TestDetachEndsOnlyMSPAccess(t *testing.T) {
	m := newMSPStand(t)
	olga, olaf, mia := m.newTech(t, "Olga", principal.RoleOwner), m.newStaff(t, "Olaf"), m.newStaff(t, "Mia")
	pending := m.enter(t, entryBy(olga))
	m.exec(t, "UPDATE org_setting SET msp_access = 'standing' WHERE org_id IN ($1, $2)", m.a.ID, m.other.ID)
	active := m.enter(t)
	elsewhere := m.enter(t, func(e *MSPEntry) { e.OrgID = m.other.ID })
	support, asks := m.active(t, by(olaf)), m.waiting(t, by(mia))
	require.Equal(t, []string{statusActive, statusPending, statusActive}, []string{active.Status, pending.Status, elsewhere.Status}, "control")
	ofMSP, ofSupport := m.live(t, m.a.ID, m.staff), m.live(t, m.a.ID, olaf)
	require.NoError(t, m.switches(t, active), "control")
	mails, inOrg, inInstance := m.mails(t), len(m.events(t, &m.a.ID)), len(m.events(t, nil))
	dbtest.Unchanged(t, m.pool, m.other.ID)

	require.NoError(t, m.detach(m.a.ID))
	assert.Equal(t, []string{statusEnded, "expired"}, []string{m.now(t, active.ID).Status, m.now(t, pending.ID).Status})
	assert.Zero(t, m.members(t, active))
	assert.Zero(t, m.mspOpen(t))
	assert.Equal(t, []string{"support_access", ""}, []string{m.asked(t, ofMSP), m.asked(t, ofSupport)})
	ends := func(prefix string) []event {
		reason := map[string]any{"reason": "msp_detached"}
		expired := m.mspEvent(prefix+"expire", "approval", pending, nil, reason)
		if _, inChild := expired.Data["requester_name"]; inChild {
			expired.Data["requester_name"] = pending.RequesterName
		}
		return []event{m.mspEvent(prefix+"end", "standing", active, nil, reason), expired}
	}
	assert.ElementsMatch(t, ends("support_access."), m.events(t, &m.a.ID)[inOrg:])
	assert.ElementsMatch(t, ends("instance.support_access."), m.events(t, nil)[inInstance:])
	assert.Equal(t, mails, m.mails(t))
	assert.Equal(t, []Request{support, asks, elsewhere}, []Request{m.now(t, support.ID), m.now(t, asks.ID), m.now(t, elsewhere.ID)})
	assert.Equal(t, []int{1, 1}, []int{m.members(t, support), m.members(t, elsewhere)})

	require.Error(t, m.switches(t, active))
	before := m.all(t)
	for _, user := range []uuid.UUID{m.staff, olga} {
		_, err := m.svc.EnterMSP(t.Context(), m.entry(entryBy(user)))
		require.ErrorIs(t, err, apperr.ErrNotFound)
	}
	_, err := m.svc.Approve(t.Context(), owner(m.a.ID, m.a.Owner), pending.ID)
	require.ErrorIs(t, err, ErrNotPending)
	assert.Equal(t, before, m.all(t))
	_, err = m.svc.Approve(t.Context(), owner(m.a.ID, m.a.Owner), asks.ID)
	require.NoError(t, err, "support of the installation")
}
