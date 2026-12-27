package audit_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestSinkOfOtherOrgStays: B's sink is on and its receiver answers. Calls of A with its id,
// deliveries of A that work and fail and a job of A that names it leave every column of B's
// row as it was and bring no event to B's receiver; then B's own event goes there alone.
func TestSinkOfOtherOrgStays(t *testing.T) {
	a, ctx := newSinkEnv(t), t.Context()
	b := a
	b.a, b.b = a.b, a.a
	toA, toB := newReceiver(t), newReceiver(t)
	ofA, _ := a.create(t, webhook("siem", toA.srv.URL), "")
	ofB, _ := b.create(t, webhook("siem", toB.srv.URL), "")
	row := func() (s string) {
		require.NoError(t, a.sys.QueryRow(ctx, "SELECT to_jsonb(s)::text FROM audit_sink s WHERE id = $1 AND enabled", ofB.ID).Scan(&s))
		return s
	}
	before := row()

	taken := ofB
	taken.Enabled = false
	for name, call := range map[string]func(id uuid.UUID) error{
		"Update": func(id uuid.UUID) error {
			taken.ID = id
			_, err := a.sinks.Update(ctx, a.admin(), taken, "")
			return err
		},
		"Reset":  func(id uuid.UUID) error { _, err := a.sinks.Reset(ctx, a.admin(), id, time.Now()); return err },
		"Test":   func(id uuid.UUID) error { _, err := a.sinks.Test(ctx, a.admin(), id); return err },
		"Delete": func(id uuid.UUID) error { return a.sinks.Delete(ctx, a.admin(), id) },
	} {
		require.ErrorIs(t, call(ofB.ID), apperr.ErrNotFound, name)
	}
	first := a.event(t, "member.invite")
	a.runUntil(t, ofA.ID, toA, first)
	toA.status.Store(http.StatusInternalServerError)
	second := a.event(t, "member.remove")
	require.Eventually(t, func() bool { return export.Run(ctx, a.deps, a.a.OrgID, ofA.ID) != nil }, 20*time.Second, 20*time.Millisecond, "A's delivery fails")
	require.True(t, toA.delivered(second), "control: A's sink was asked")
	require.NoError(t, export.Run(ctx, a.deps, a.a.OrgID, ofB.ID), "a job of A with B's sink finds none")
	assert.Equal(t, before, row())
	assert.Empty(t, toB.deliveries())

	own := b.event(t, "member.invite")
	b.runUntil(t, ofB.ID, toB, own)
	assert.NotEqual(t, before, row(), "control: B's own delivery is in its row")
	assert.False(t, toB.delivered(first) || toB.delivered(second), "events of A at B")
	assert.False(t, toA.delivered(own), "an event of B at A")
}
