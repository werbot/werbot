package orglife

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestDetachTwice: of two detachments of one child the second one waits and finds no
// parent, so each journal has one event. No connection of the pool keeps
// werbot.detach_org, with which the parent of this child could be taken away again.
func TestDetachTwice(t *testing.T) {
	r := newLifeRig(t)
	child, untouched := r.family(t)
	detach := func() error { _, err := r.life.Detach(context.Background(), child.ID); return err }
	first, second := dbtest.InOrder(t, r.sys, detach, detach, "SELECT FROM org_setting WHERE org_id = $1 FOR UPDATE", child.ID)
	require.NoError(t, first)
	require.ErrorIs(t, second, errNoParent)
	assert.Equal(t, 3, one[int](t, r.rig, "SELECT count(*) FROM audit_event WHERE action LIKE '%.detach'"))
	untouched()

	idle := r.life.pool.AcquireAllIdle(t.Context())
	assert.NotEmpty(t, idle, "control")
	for _, c := range idle {
		var set string
		assert.NoError(t, c.QueryRow(t.Context(), "SELECT coalesce(current_setting('werbot.detach_org', true), '')").Scan(&set))
		assert.Empty(t, set)
		c.Release()
	}
}
