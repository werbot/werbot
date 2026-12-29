package orglife

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/sdk/recordings"
)

const refusedChildren = "organization has child organizations: failed precondition"

// family gives A and B a child each. untouched checks that B and its child are as before.
func (r *lifeRig) family(t *testing.T) (child dbtest.Tenant, untouched func()) {
	t.Helper()
	child = dbtest.NewChildTenant(t, r.pool, r.a.ID, "child-of-a")
	other := dbtest.NewChildTenant(t, r.pool, r.b.ID, "child-of-b")
	r.signIn(t, child)
	r.signIn(t, other)
	ofB := func() []any {
		return []any{r.row(t, r.b.ID), r.row(t, other.ID), r.named(t, r.b.ID), r.named(t, other.ID)}
	}
	before := ofB()
	return child, func() { t.Helper(); assert.Equal(t, before, ofB()) }
}

// TestDeleteParentWithChildren: neither way deletes an organization while it has a child,
// whatever the state of the child is. Everybody stays signed in. Once the child is gone
// both ways do, and its owner can take the deletion back.
func TestDeleteParentWithChildren(t *testing.T) {
	r := newLifeRig(t)
	r.deletes(t, month, "control: no child")
	r.signIn(t, r.a)
	child, untouched := r.family(t)
	for _, state := range []string{"active", "suspended", "pending_deletion"} {
		r.exec(t, "UPDATE organization SET state = $2, purge_after = CASE WHEN $2 = 'pending_deletion' THEN now() END WHERE id = $1", child.ID, state)
		r.refused(t, refusedChildren, "the child is "+state)
	}
	require.Contains(t, r.row(t, r.a.ID), "active | f | f | 1 |", "the member of A is signed in")

	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'test' WHERE org_id <> $1", r.a.ID)
	r.refused(t, refusedChildren, "there is no other owner either: the child comes first")
	r.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL")
	untouched()

	r.exec(t, "DELETE FROM organization WHERE id = $1", child.ID)
	r.deletes(t, month, "the child is gone")
	_, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err)
	require.NoError(t, r.life.Restore(t.Context(), ownerOf(r.a)))
	assert.Contains(t, r.row(t, r.a.ID), "active | f | f |")
	untouched()
}

// TestDeleteChild: a child is deleted and restored like any other organization, by its
// owner and by an instance admin. It stays a child, and nothing of its parent changes.
func TestDeleteChild(t *testing.T) {
	r := newLifeRig(t)
	child, untouched := r.family(t)
	parent := func() []any { return []any{r.row(t, r.a.ID), r.named(t, r.a.ID)} }
	before := parent()

	_, err := r.life.Delete(t.Context(), ownerOf(child), child.Name)
	require.NoError(t, err)
	assert.Equal(t, "pending_deletion | t | "+child.Owner.String()+" | f | 0 | organization.delete", r.row(t, child.ID))
	require.NoError(t, r.life.Restore(t.Context(), ownerOf(child)))
	assert.Equal(t, "active | f | f | 0 | organization.delete,organization.restore", r.row(t, child.ID))

	_, err = r.life.DeleteByAdmin(t.Context(), r.admin, child.ID)
	require.NoError(t, err)
	require.NoError(t, r.life.Resume(t.Context(), r.admin, child.ID))
	assert.Contains(t, r.row(t, child.ID), "active | f | f | 0 |")
	assert.Equal(t, r.a.ID, one[uuid.UUID](t, r.rig, "SELECT parent_id FROM organization WHERE id = $1", child.ID))
	assert.Equal(t, before, parent())
	untouched()
}

// TestCreateChildBesideDeletion: of a deletion and the creation of a child at once the
// second one waits for the first and is refused.
func TestCreateChildBesideDeletion(t *testing.T) {
	r := newLifeRig(t)
	_, untouched := r.family(t)
	r.exec(t, "DELETE FROM organization WHERE parent_id = $1", r.a.ID)
	// create makes a child of A, as whoever has the right does, and calls before the commit.
	create := func(before func()) error {
		return dbx.System(t.Context(), r.pool, dbx.ReasonModule, func(tx pgx.Tx) error {
			if err := orgstate.RequireActive(t.Context(), tx, r.a.ID); err != nil {
				return err
			}
			_, err := tx.Exec(t.Context(), "INSERT INTO organization (name, parent_id) VALUES ('child', $1)", r.a.ID)
			before()
			return err
		})
	}
	children := func() int {
		return one[int](t, r.rig, "SELECT count(*) FROM organization WHERE parent_id = $1", r.a.ID)
	}

	answer := make(chan error, 1)
	require.NoError(t, create(func() {
		go func() { _, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name); answer <- err }()
		r.waitLock(t, 1)
	}))
	require.EqualError(t, <-answer, refusedChildren, "the creation came first")
	assert.Contains(t, r.row(t, r.a.ID), "active | f | f | 1")
	assert.Equal(t, 1, children())

	r.exec(t, "DELETE FROM organization WHERE parent_id = $1", r.a.ID)
	r.life.holds = func(ctx context.Context) ([]recordings.Window, error) {
		if r.looks++; r.looks == 2 { // A is locked
			go func() { answer <- create(func() {}) }()
			r.waitLock(t, 1)
		}
		return nil, ctx.Err()
	}
	r.looks = 0
	_, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err)
	require.EqualError(t, <-answer, refusedPending, "the deletion came first")
	assert.Zero(t, children())
	untouched()
}
