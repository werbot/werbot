package orglife

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// quota sets a quota of org.
func (r *lifeRig) quota(t *testing.T, org uuid.UUID, limit string, value int, setBy string) {
	t.Helper()
	r.exec(t, `INSERT INTO org_limit (org_id, "limit", value, set_by) VALUES ($1, $2, $3, $4)`, org, limit, value, setBy)
}

// tie is what a detachment changes of org: its parent, msp_access and its quotas.
func (r *lifeRig) tie(t *testing.T, org uuid.UUID) string {
	t.Helper()
	return one[string](t, r.rig, `SELECT concat_ws(' ', coalesce(parent_id::text, 'none'), (SELECT msp_access FROM org_setting WHERE org_id = o.id),
		(SELECT string_agg("limit" || '=' || value || ' by ' || set_by, ',' ORDER BY "limit") FROM org_limit WHERE org_id = o.id)) FROM organization o WHERE id = $1`, org)
}

// TestDetachOrganization: the child has no parent, no standing access and no quota of the
// parent any more, everything else of it stays, and each of the three journals has one
// event of the system. Support ends while the parent is known. The parent can be deleted
// then. Neither the other child of A nor B and its child change.
func TestDetachOrganization(t *testing.T) {
	r := newLifeRig(t)
	child, sister := dbtest.NewChildTenant(t, r.pool, r.a.ID, "child"), dbtest.NewChildTenant(t, r.pool, r.a.ID, "sister")
	ofB := dbtest.NewChildTenant(t, r.pool, r.b.ID, "of-b")
	r.signIn(t, child)
	r.exec(t, "UPDATE org_setting SET msp_access = 'standing'")
	setBy := "msp:" + r.a.Admin.String()
	for _, org := range []uuid.UUID{child.ID, sister.ID, ofB.ID} {
		r.quota(t, org, "active_humans", 5, setBy)
		r.quota(t, org, "gateway_pools", 2, "msp:"+uuid.NewString())
		r.quota(t, org, "users", 7, "operator")
	}
	dbtest.Unchanged(t, r.pool, r.b.ID)
	dbtest.Unchanged(t, r.pool, ofB.ID)
	was := []string{r.tie(t, sister.ID), r.tie(t, ofB.ID)}
	require.Contains(t, r.tie(t, child.ID), r.a.ID.String()+" standing active_humans=5 by "+setBy, "control")
	rows, inParent, installation := dbtest.Rows(t, r.pool, child.ID), dbtest.Rows(t, r.pool, r.a.ID), one[int](t, r.rig, "SELECT count(*) FROM audit_event WHERE org_id IS NULL")
	r.support.on = func(tx pgx.Tx, call string) error {
		var parent *uuid.UUID
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT parent_id FROM organization WHERE id = $1", child.ID).Scan(&parent))
		assert.Equal(t, &r.a.ID, parent, call)
		return nil
	}

	var got Detached
	assert.Equal(t, []string{"werbot_org_changed " + child.ID.String(), "werbot_org_plan_changed " + child.ID.String()}, r.notified(t, func() {
		var err error
		got, err = r.life.Detach(t.Context(), child.ID)
		require.NoError(t, err)
	}))
	assert.Equal(t, Detached{Name: child.Name, ParentID: r.a.ID, ParentName: r.a.Name, Quotas: map[string]int64{"active_humans": 5, "gateway_pools": 2}}, got)
	assert.Equal(t, []string{"lock " + child.ID.String(), "detach " + child.ID.String()}, r.support.calls)
	assert.Equal(t, "none approval users=7 by operator", r.tie(t, child.ID))
	id, parent := child.ID.String(), r.a.ID.String()
	assert.Equal(t, `system organization `+id+` {"via": "werbot-server", "limits": {"active_humans": 5, "gateway_pools": 2}, "msp_parent_org_id": "`+parent+`", "msp_parent_org_name": "`+r.a.Name+`"} f`,
		r.event(t, "organization.detach"))
	assert.Equal(t, `system organization `+id+` {"via": "werbot-server", "name": "`+child.Name+`", "child_id": "`+id+`"} f`, r.event(t, "msp.child.detach"))
	assert.Equal(t, `system organization `+id+` {"via": "werbot-server", "name": "`+child.Name+`", "org_id": "`+id+`", "parent_id": "`+parent+`"} f`, r.event(t, "instance.org.detach"))
	assert.Equal(t, []uuid.UUID{child.ID, r.a.ID}, one[[]uuid.UUID](t, r.rig, "SELECT array_agg(org_id ORDER BY action DESC) FROM audit_event WHERE action IN ('organization.detach', 'msp.child.detach')"))
	rows["audit_event"]++
	rows["org_limit"] -= 2
	assert.Equal(t, rows, dbtest.Rows(t, r.pool, child.ID), "everything else of the child stays, its sign-ins too")
	inParent["audit_event"]++
	assert.Equal(t, inParent, dbtest.Rows(t, r.pool, r.a.ID))
	assert.Equal(t, installation+1, one[int](t, r.rig, "SELECT count(*) FROM audit_event WHERE org_id IS NULL"))
	assert.Equal(t, was, []string{r.tie(t, sister.ID), r.tie(t, ofB.ID)})

	r.support.on = nil
	_, err := r.life.Detach(t.Context(), child.ID)
	require.EqualError(t, err, "organization has no parent: failed precondition")
	_, err = r.life.Detach(t.Context(), sister.ID)
	require.NoError(t, err)
	r.deletes(t, month, "no child is left")
}

// TestDetachRefusals: nothing is written for an organization without a parent, without an
// owner who is enabled, or in a state in which its members cannot use it. A suspended child
// is detached and stays suspended.
func TestDetachRefusals(t *testing.T) {
	r := newLifeRig(t)
	child, untouched := r.family(t)
	r.exec(t, "UPDATE org_setting SET msp_access = 'standing' WHERE org_id = $1", child.ID)
	r.quota(t, child.ID, "active_humans", 5, "msp:x")
	const (
		noParent = "organization has no parent: failed precondition"
		noOwner  = "organization has no enabled owner: invite one first with werbot-server invite-owner: failed precondition"
		owner    = "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL, role = CASE WHEN user_id = $2 THEN 'owner' ELSE role END WHERE org_id = $1"
		active   = "UPDATE organization SET state = 'active', purge_after = NULL, purge_started_at = NULL WHERE id = $1"
	)
	state := func() []any {
		return []any{r.tie(t, child.ID), r.named(t, child.ID), r.named(t, r.a.ID), one[int](t, r.rig, "SELECT count(*) FROM audit_event")}
	}
	refused := func(why, text string, org uuid.UUID) {
		t.Helper()
		before := state()
		r.support.calls = nil
		assert.Empty(t, r.notified(t, func() {
			_, err := r.life.Detach(t.Context(), org)
			assert.EqualError(t, err, text, why)
		}), why)
		assert.Equal(t, []string{"lock " + org.String()}, r.support.calls, why)
		assert.Equal(t, before, state(), why)
	}
	refused("the parent", noParent, r.a.ID)
	refused("an unknown one", "organization not found: not found", uuid.New())
	for why, c := range map[string]struct{ set, text string }{
		"its owner is disabled": {"UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND role = 'owner'", noOwner},
		"an admin at most":      {"UPDATE membership SET role = 'admin' WHERE org_id = $1", noOwner},
		"it waits for deletion": {"UPDATE organization SET state = 'pending_deletion', purge_after = now() WHERE id = $1", refusedPending},
		"its purge has begun":   {"UPDATE organization SET state = 'pending_deletion', purge_after = now(), purge_started_at = now() WHERE id = $1", refusedPurging},
		"it is blocked":         {"UPDATE organization SET state = 'blocked' WHERE id = $1", "organization blocked: failed precondition"},
	} {
		r.exec(t, c.set, child.ID)
		refused(why, c.text, child.ID)
		r.exec(t, active, child.ID)
		r.exec(t, owner, child.ID, child.Owner)
	}
	r.support.on = func(_ pgx.Tx, call string) error {
		if call == "detach" {
			return errors.New("lost")
		}
		return nil
	}
	before := state()
	_, err := r.life.Detach(t.Context(), child.ID)
	require.EqualError(t, err, "lost")
	assert.Equal(t, before, state(), "an access that cannot end")
	untouched()

	r.support.on = nil
	r.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", child.ID)
	_, err = r.life.Detach(t.Context(), child.ID)
	require.NoError(t, err)
	assert.Equal(t, "none approval", r.tie(t, child.ID))
	assert.Contains(t, r.row(t, child.ID), "suspended | f | f |")
}

// TestDetachBesideDeletion: a detachment meets the deletion of the child and that of the
// parent. The second one of the child waits and goes by what the first one did; the parent
// has its child until the detachment is done.
func TestDetachBesideDeletion(t *testing.T) {
	const settings, sessions = "SELECT FROM org_setting WHERE org_id = $1 FOR UPDATE", "SELECT FROM user_session WHERE org_id = $1 FOR UPDATE"
	r := newLifeRig(t)
	child, untouched := r.family(t)
	detach := func() error { _, err := r.life.Detach(t.Context(), child.ID); return err }
	remove := func() error { _, err := r.life.Delete(t.Context(), ownerOf(child), child.Name); return err }
	parent := func() error { _, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name); return err }

	deleted, detached := dbtest.InOrder(t, r.sys, remove, detach, sessions, child.ID)
	require.NoError(t, deleted)
	require.EqualError(t, detached, refusedPending)
	assert.Contains(t, r.tie(t, child.ID), r.a.ID.String())

	require.NoError(t, r.life.Restore(t.Context(), ownerOf(child)))
	detached, deleted = dbtest.InOrder(t, r.sys, detach, parent, settings, child.ID)
	require.NoError(t, detached)
	require.EqualError(t, deleted, refusedChildren)
	assert.Contains(t, r.tie(t, child.ID), "none")
	require.NoError(t, parent(), "again")
	require.NoError(t, r.life.Restore(t.Context(), ownerOf(r.a)))

	r.exec(t, "UPDATE organization SET parent_id = $2 WHERE id = $1", child.ID, r.a.ID)
	detached, deleted = dbtest.InOrder(t, r.sys, detach, remove, settings, child.ID)
	require.NoError(t, detached)
	require.NoError(t, deleted)
	assert.Contains(t, r.tie(t, child.ID), "none")
	assert.Contains(t, r.row(t, child.ID), "pending_deletion")
	untouched()
}
