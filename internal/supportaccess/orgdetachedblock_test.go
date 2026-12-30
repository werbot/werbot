package supportaccess

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestDetachMeetsBlock: a child is detached while its parent is blocked. Who comes first
// ends the entry, the other one finds it closed, and both succeed. A child of a blocked
// parent can be detached.
func TestDetachMeetsBlock(t *testing.T) {
	for _, first := range []string{"block", "detachment"} {
		t.Run(first+" first", func(t *testing.T) {
			m := newMSPStand(t)
			admin, life := m.operator(t), m.lifecycle(m.ids.RevokeOrgSessions)
			m.setAccess(t, "standing")
			r := m.enter(t)
			block := func() error { return life.Block(context.Background(), admin, m.parent.ID) }
			one, two, reason := block, func() error { return m.detach(m.a.ID) }, "msp_blocked"
			if first == "detachment" {
				one, two, reason = two, one, "msp_detached"
			}
			err1, err2 := dbtest.InOrder(t, m.sys, one, two, "SELECT FROM membership WHERE support_request_id = $1 FOR UPDATE", r.ID)
			require.NoError(t, err1)
			require.NoError(t, err2)
			assert.Zero(t, m.mspOpen(t))
			assert.Equal(t, statusEnded, m.now(t, r.ID).Status)
			assert.Equal(t, reason, m.lastEvent(t).Data["reason"])
		})
	}
}

// TestDetachMeetsBlockWithoutDeadlock: many times children are detached, some twice at once,
// while admins of the parent enter them and the parent is blocked and resumed.
func TestDetachMeetsBlockWithoutDeadlock(t *testing.T) {
	m := newMSPStand(t)
	m.svc.cfg.Channels = nil // the one of the stand is for one call at a time
	admin, life := m.operator(t), m.lifecycle(m.ids.RevokeOrgSessions)
	home, _ := m.customer(t)
	m.meetRoles(t, 40, func(t *testing.T) roleRound {
		m.exec(t, "UPDATE organization SET state = 'active' WHERE id = $1", m.parent.ID)
		r := roleRound{homes: map[uuid.UUID]uuid.UUID{}, ops: map[string]func(context.Context) error{
			"block": func(ctx context.Context) error { return life.Block(ctx, admin, m.parent.ID) }, "expire": m.svc.Expire}}
		open, _ := m.newChild(t, "standing")
		runs, _ := m.newChild(t, "standing")
		for name, org := range map[string]uuid.UUID{"open": open, "runs": runs, "runs again": runs} {
			r.ops["detach "+name] = func(ctx context.Context) error { _, err := life.Detach(ctx, org); return err }
		}
		for _, name := range []string{"Kim", "Lee"} {
			id := m.newTech(t, name, principal.RoleAdmin)
			m.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", home, id)
			enter := func(ctx context.Context, org uuid.UUID) error {
				_, err := m.svc.EnterMSP(ctx, m.entry(entryBy(id), to(org)))
				return err
			}
			require.NoError(t, enter(t.Context(), runs))
			r.ops["enter "+name] = func(ctx context.Context) error { return enter(ctx, open) }
		}
		return r
	})
	assert.Zero(t, m.mspOpen(t))
	assert.Equal(t, one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE action = 'organization.detach'"),
		one[int](t, m.stand, "SELECT count(DISTINCT org_id) FROM audit_event WHERE action = 'organization.detach'"), "nobody is detached twice")
	t.Logf("detached %d, ended by the block %d, by the detachment %d",
		one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE action = 'organization.detach'"),
		one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE org_id IS NOT NULL AND data->>'reason' = 'msp_blocked'"),
		one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE org_id IS NOT NULL AND data->>'reason' = 'msp_detached'"))
}
