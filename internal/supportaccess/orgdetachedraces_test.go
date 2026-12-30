package supportaccess

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestDetachMeetsEntry: an entry, or the approval of one, that comes before the detachment
// ends with it, and one that comes after it is refused.
func TestDetachMeetsEntry(t *testing.T) {
	ctx := context.Background()
	const settings = "SELECT FROM org_setting WHERE org_id = $1 FOR UPDATE"
	for _, op := range []string{"entry", "approval"} {
		for _, first := range []string{op, "detachment"} {
			t.Run(op+", "+first+" first", func(t *testing.T) {
				m := newMSPStand(t)
				detach := func() error { return m.detach(m.a.ID) }
				gate, id, late := settings, m.a.ID, errNoChild
				access := func() error { _, err := m.svc.EnterMSP(ctx, m.entry()); return err }
				if op == "approval" {
					r := m.enter(t)
					access = func() error { _, err := m.svc.Approve(ctx, owner(m.a.ID, m.a.Owner), r.ID); return err }
					gate, id, late = "SELECT FROM support_access_request WHERE id = $1 FOR UPDATE", r.ID, ErrNotPending
				}
				m.setAccess(t, "standing")
				if first == "detachment" {
					detached, entered := dbtest.InOrder(t, m.sys, detach, access, settings, m.a.ID)
					require.NoError(t, detached)
					require.ErrorIs(t, entered, late)
				} else {
					entered, detached := dbtest.InOrder(t, m.sys, access, detach, gate, id)
					require.NoError(t, entered)
					require.NoError(t, detached)
					assert.Equal(t, 1, one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'support_access.end' AND data->>'reason' = 'msp_detached'", m.a.ID))
				}
				assert.Nil(t, one[*uuid.UUID](t, m.stand, "SELECT parent_id FROM organization WHERE id = $1", m.a.ID))
				assert.Zero(t, m.mspOpen(t))
			})
		}
	}
}

// TestDetachLockOrder: while the detachment waits for the account of who entered, for the
// child or for the temporary membership, the rows that come later in the order are free, as
// for a deletion.
func TestDetachLockOrder(t *testing.T) {
	m := newMSPStand(t)
	order := []string{
		"SELECT FROM users WHERE id = (SELECT requested_by FROM support_access_request WHERE id = $1) FOR NO KEY UPDATE",
		"SELECT FROM organization WHERE id = (SELECT org_id FROM support_access_request WHERE id = $1) FOR NO KEY UPDATE",
		"SELECT FROM membership WHERE support_request_id = $1 FOR NO KEY UPDATE",
		"SELECT FROM support_access_request WHERE id = $1 FOR UPDATE",
	}
	for i, first := range order {
		m.exec(t, "UPDATE organization SET parent_id = $2 WHERE id = $1", m.a.ID, m.parent.ID)
		m.setAccess(t, "standing")
		r := m.enter(t)
		tx, err := m.sys.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck // lets the detachment go on after a failure
		_, err = tx.Exec(t.Context(), first, r.ID)
		require.NoError(t, err)
		done := m.started(t, func() error { return m.detach(m.a.ID) })
		require.Empty(t, done, "it waits for %s", first)
		for _, then := range order[i+1:] {
			_, err = tx.Exec(t.Context(), then+" NOWAIT", r.ID)
			require.NoError(t, err, "%s, then %s", first, then)
		}
		require.NoError(t, tx.Rollback(t.Context()))
		require.NoError(t, <-done)
		assert.Zero(t, m.mspOpen(t))
	}
}

// TestDetachMeetsBusyRequester: somebody enters after the detachment has locked the accounts
// that it knew, and another transaction has that account: nothing changes, and the operator
// tries again. The account of a request of support of the installation does not matter.
func TestDetachMeetsBusyRequester(t *testing.T) {
	m := newMSPStand(t)
	m.setAccess(t, "standing")
	olaf := m.newStaff(t, "Olaf")
	for _, c := range []struct {
		name string
		ask  func() uuid.UUID
		want error
	}{
		{"an entry", func() uuid.UUID { m.enter(t); return m.staff }, errRequesterBusy},
		{"support", func() uuid.UUID { m.waiting(t, by(olaf)); return olaf }, nil},
	} {
		tx, err := m.sys.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck // only held a lock
		life := m.lifecycleWith(lateRequest{m.svc, func() {
			_, err := tx.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE", c.ask())
			require.NoError(t, err)
		}}, nil)
		before := one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE action LIKE '%detach'")
		_, err = life.Detach(t.Context(), m.a.ID)
		require.ErrorIs(t, err, c.want, c.name)
		require.NoError(t, tx.Rollback(t.Context()))
		if c.want != nil {
			assert.Equal(t, before, one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE action LIKE '%detach'"), c.name)
			assert.Equal(t, m.parent.ID, one[uuid.UUID](t, m.stand, "SELECT parent_id FROM organization WHERE id = $1", m.a.ID), c.name)
		}
	}
	assert.Zero(t, m.mspOpen(t))
}

// TestDetachHoldsNobodyUp: when an access has ended and the rest has to wait, the detachment
// gives up after two seconds, as a deletion does, and nothing has changed.
func TestDetachHoldsNobodyUp(t *testing.T) {
	m := newMSPStand(t)
	m.setAccess(t, "standing")
	r := m.enter(t)
	tx, err := m.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // only held a lock
	_, err = tx.Exec(t.Context(), "SELECT FROM org_setting WHERE org_id = $1 FOR UPDATE", m.a.ID)
	require.NoError(t, err)
	start := time.Now()
	err = m.detach(m.a.ID)
	require.EqualError(t, err, "the organization has not been changed, try again later: unavailable")
	assert.Less(t, time.Since(start), 5*time.Second)
	require.NoError(t, tx.Rollback(t.Context()))
	assert.Equal(t, r, m.now(t, r.ID))
	assert.Equal(t, 1, m.members(t, r))
	require.NoError(t, m.detach(m.a.ID), "control")
	assert.Zero(t, m.mspOpen(t))
}

// TestDetachMeetsEverythingWithoutDeadlock: children are detached while admins of the parent
// lose and get their role, enter them, take their entries back, and owners approve, revoke
// and change the settings. No entry is left in an organization without a parent.
func TestDetachMeetsEverythingWithoutDeadlock(t *testing.T) {
	m := newMSPStand(t)
	m.svc.cfg.Channels = nil // the one of the stand is for one call at a time
	var detached atomic.Int64
	m.meetRoles(t, 60, func(t *testing.T) roleRound {
		r := roleRound{homes: map[uuid.UUID]uuid.UUID{m.parent.ID: m.parent.Owner}, ops: map[string]func(context.Context) error{"expire": m.svc.Expire}}
		open, opener := m.newChild(t, "standing")
		asked, decides := m.newChild(t, "approval")
		runs, revokes := m.newChild(t, "standing")
		for name, org := range map[string]uuid.UUID{"open": open, "asked": asked, "runs": runs} {
			r.ops["detach "+name] = func(ctx context.Context) error {
				_, err := m.lifecycle(nil).Detach(ctx, org)
				if err == nil {
					detached.Add(1)
				}
				return err
			}
		}
		r.ops["settings"] = func(ctx context.Context) error {
			_, err := m.ids.UpdateSettings(ctx, owner(open, opener), identity.OrgSettings{MaskOutput: "all"}, []string{"mask_output"})
			return err
		}
		for _, name := range []string{"Kim", "Lee"} {
			id := m.newTech(t, name, principal.RoleAdmin)
			r.people = append(r.people, id)
			enter := func(ctx context.Context, org uuid.UUID) (Request, error) {
				return m.svc.EnterMSP(ctx, m.entry(entryBy(id), func(e *MSPEntry) { e.OrgID = org }))
			}
			waits, err := enter(t.Context(), asked)
			require.NoError(t, err)
			running, err := enter(t.Context(), runs)
			require.NoError(t, err)
			r.ops["enter "+name] = func(ctx context.Context) error { _, err := enter(ctx, open); return err }
			r.ops["approve "+name] = func(ctx context.Context) error {
				_, err := m.svc.Approve(ctx, owner(asked, decides), waits.ID)
				return err
			}
			r.ops["revoke "+name] = func(ctx context.Context) error {
				_, err := m.svc.Revoke(ctx, owner(runs, revokes), running.ID)
				return err
			}
		}
		return r
	})
	assert.Greater(t, detached.Load(), int64(60), "control")
	assert.Positive(t, one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE data->>'reason' = 'msp_detached'"), "control: it has met some")
	assert.Zero(t, m.mspOpen(t))
	assert.NoError(t, m.svc.Expire(t.Context()))
	assert.ErrorIs(t, m.detach(uuid.New()), apperr.ErrNotFound)
}
