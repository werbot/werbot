package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
)

const setState = "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1"

// TestRecordingRetentionPendingDeletion: an organization that is to be deleted
// keeps its recordings, those a plan and those a rule let go, because its owner
// can bring it back. A suspended one goes on losing them, and so does another
// organization.
func TestRecordingRetentionPendingDeletion(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	b := dbtest.Seed(t, e.pool)
	planned, ruled := e.recorded(t, e.f, "8 days"), e.recorded(t, e.f, "8 days")
	e.exec(t, "UPDATE recording SET retain_until = now() - interval '1 hour' WHERE session_id = $1", ruled)
	inB := e.recorded(t, b, "8 days")
	plans.days[e.f.OrgID], plans.days[b.OrgID] = 7, 7

	e.exec(t, setState, e.f.OrgID, "pending_deletion")
	n, err := e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.True(t, e.kept(t, e.f.OrgID, planned))
	assert.True(t, e.kept(t, e.f.OrgID, ruled), "retain_until")
	assert.False(t, e.kept(t, b.OrgID, inB), "B")
	assert.Empty(t, e.retentionEvents(t, e.f.OrgID))

	e.exec(t, setState, e.f.OrgID, "suspended")
	n, err = e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.False(t, e.kept(t, e.f.OrgID, planned))
	assert.False(t, e.kept(t, e.f.OrgID, ruled))
}

// TestRecordingRetentionDeletionDuringPass: a deletion that commits after the pass
// has chosen its organizations still keeps the recordings of that organization.
func TestRecordingRetentionDeletionDuringPass(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	b := dbtest.Seed(t, e.pool)
	inA, inB := e.recorded(t, e.f, "8 days"), e.recorded(t, b, "8 days")
	plans.days[e.f.OrgID], plans.days[b.OrgID] = 7, 7
	asked := false
	keep := func(ctx context.Context, org uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), func() error, error) {
		if org == e.f.OrgID {
			asked = true
			e.exec(t, setState, org, "pending_deletion")
		}
		return plans.keep(ctx, org)
	}
	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, nil, keep, time.Now(), nil)
	require.NoError(t, err)
	assert.True(t, asked, "control: the pass had chosen the organization")
	assert.Equal(t, 1, n)
	assert.True(t, e.kept(t, e.f.OrgID, inA))
	assert.False(t, e.kept(t, b.OrgID, inB), "B")
}

// TestRecordingRetentionBlocked: a blocked organization keeps its recordings, those a plan
// and those a rule let go, also when the block commits after the pass has chosen its
// organizations. Active again, it loses them. B loses its own all the time.
func TestRecordingRetentionBlocked(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	b := dbtest.Seed(t, e.pool)
	planned, ruled := e.recorded(t, e.f, "8 days"), e.recorded(t, e.f, "8 days")
	e.exec(t, "UPDATE recording SET retain_until = now() - interval '1 hour' WHERE session_id = $1", ruled)
	plans.days[e.f.OrgID], plans.days[b.OrgID] = 7, 7
	during := func(ctx context.Context, org uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), func() error, error) {
		if org == e.f.OrgID {
			e.exec(t, setState, org, "blocked")
		}
		return plans.keep(ctx, org)
	}
	for name, pass := range map[string]func() (int, error){
		"blocked during the pass": func() (int, error) {
			return session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, nil, during, time.Now(), nil)
		},
		"blocked before": func() (int, error) {
			return session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, nil, func(ctx context.Context, org uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), func() error, error) {
				assert.NotEqual(t, e.f.OrgID, org, "a blocked organization is not chosen")
				return plans.keep(ctx, org)
			}, time.Now(), nil)
		},
	} {
		e.exec(t, setState, e.f.OrgID, map[bool]string{true: "blocked", false: "active"}[name == "blocked before"])
		inB := e.recorded(t, b, "8 days")
		n, err := pass()
		require.NoError(t, err, name)
		assert.Equal(t, 1, n, name)
		assert.False(t, e.kept(t, b.OrgID, inB), "%s: B", name)
		assert.True(t, e.kept(t, e.f.OrgID, planned), name)
		assert.True(t, e.kept(t, e.f.OrgID, ruled), "%s: retain_until", name)
		assert.Empty(t, e.retentionEvents(t, e.f.OrgID), name)
	}
	e.exec(t, setState, e.f.OrgID, "active")
	n, err := e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}
