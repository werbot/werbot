package orglife

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// signed adds a row of tn to every table of refusing.
func (r *rig) signed(t *testing.T, tn dbtest.Tenant) {
	t.Helper()
	r.exec(t, "INSERT INTO mod_plan (id, org_id) VALUES ($1, $1)", tn.ID)
	r.exec(t, "INSERT INTO mod_link (id) VALUES ($1)", tn.ID)
	r.exec(t, "INSERT INTO mod_signed (id, org_id, plan_id) VALUES ($1, $1, $1)", tn.ID)
	r.exec(t, "INSERT INTO mod_note (id, org_id) VALUES ($1, $1)", tn.ID)
}

// TestPurgeParentAndChild: the purge runs to its end for an ordinary organization, for a
// child, and for a parent once the purge of its child is over, each time with rows of
// modules too, those that go with the organization among them. Everything else stays as it
// was: the parent of the child, and B with a child of its own.
func TestPurgeParentAndChild(t *testing.T) {
	t.Parallel()
	const under = "UPDATE organization SET parent_id = $2 WHERE id = $1"
	for name, prepare := range map[string]func(t *testing.T, r *purgerRig){
		"ordinary": func(*testing.T, *purgerRig) {},
		"child": func(t *testing.T, r *purgerRig) {
			t.Helper()
			r.exec(t, under, r.a.ID, dbtest.NewTenant(t, r.pool, "parent").ID)
		},
		"parent without children": func(t *testing.T, r *purgerRig) {
			t.Helper()
			r.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL WHERE id = $1", r.a.ID)
			child := dbtest.NewChildTenant(t, r.pool, r.a.ID, "child")
			r.exec(t, "UPDATE recording SET store = 's3'")
			r.exec(t, "UPDATE org_export SET store = 's3'")
			r.signed(t, child)
			r.due(t, child)
			require.False(t, r.run(t))
			require.Empty(t, r.rig.named(t, child.ID), "the child is purged: %s", r.log)
			require.False(t, r.gone(t), "control")
			r.due(t, r.a)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			r.migrate(t, strings.ReplaceAll(refusing, "%s", "BEFORE"))
			ofB := dbtest.NewChildTenant(t, r.pool, r.b.ID, "of-b")
			for _, tn := range []dbtest.Tenant{r.a, r.b, ofB} {
				r.signed(t, tn)
			}
			prepare(t, r)
			others := r.others(t)
			require.Equal(t, 1, r.rig.named(t, r.a.ID)["mod_signed"], "control")
			require.False(t, r.run(t))
			r.requirePurged(t)
			assert.Equal(t, others, r.others(t))
			assert.Equal(t, r.b.ID, one[uuid.UUID](t, r.rig, "SELECT parent_id FROM organization WHERE id = $1", ofB.ID))
		})
	}
}

// TestPurgeEndsAccessesByPerson: the last step ends the support accesses of two members by
// the id of the person, whatever the order of their rows, as every other change of several
// people does. While it waits for the access of the first one it has nothing of the second.
func TestPurgeEndsAccessesByPerson(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	low, ofLow := dbtest.NewSupport(t, r.pool, r.b)
	high, ofHigh := dbtest.NewSupport(t, r.pool, r.b)
	if bytes.Compare(low[:], high[:]) > 0 {
		low, high, ofLow, ofHigh = high, low, ofHigh, ofLow
	}
	for _, id := range []uuid.UUID{high, low} { // the order of the rows
		r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", r.a.ID, id)
	}
	for _, request := range []uuid.UUID{ofLow, ofHigh} {
		dbtest.GrantSupport(t, r.pool, request)
	}
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock_shared(support_end_queue($1, $2))", r.b.ID, low)
	require.NoError(t, err)
	done := make(chan bool, 1)
	go func() { more, _ := r.purger.Run(t.Context()); done <- more }()
	r.waitLock(t, 1)
	assert.True(t, one[bool](t, r.rig, "SELECT pg_try_advisory_xact_lock_shared(support_end_queue($1, $2))", r.b.ID, high))
	require.NoError(t, tx.Commit(t.Context()))
	require.False(t, <-done)
	r.requirePurged(t)
	assert.Equal(t, []string{"requester_removed", "requester_removed"}, []string{dbtest.SupportState(t, r.pool, ofLow), dbtest.SupportState(t, r.pool, ofHigh)})
}
