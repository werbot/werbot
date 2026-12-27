package session_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// slowStore waits before each Delete of org, or until ctx ends when wait is 0,
// and records which organization each Delete was for.
type slowStore struct {
	session.RecordingStore
	org   uuid.UUID
	wait  time.Duration
	order []uuid.UUID
}

func (s *slowStore) Delete(ctx context.Context, org, sess uuid.UUID, objects []recordings.Object) error {
	s.order = append(s.order, org)
	if org == s.org {
		after := time.After(s.wait)
		if s.wait == 0 {
			after = nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-after:
		}
	}
	return s.RecordingStore.Delete(ctx, org, sess, objects)
}

// TestRecordingRetentionBlockedOrg: a store that does not answer for A ends
// only the turn of A, also when A comes first; its recordings stay.
func TestRecordingRetentionBlockedOrg(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	b := dbtest.Seed(t, e.pool)
	stuck := []uuid.UUID{e.recorded(t, e.f, "9 days"), e.recorded(t, e.f, "8 days")}
	plans.days[e.f.OrgID], plans.days[b.OrgID] = 7, 7
	for range 30 {
		inB, store := e.recorded(t, b, "8 days"), &slowStore{RecordingStore: e.store, org: e.f.OrgID}
		n, err := session.ApplyRecordingRetentionTurns(t.Context(), e.pool, session.StaticStores(store, "fs"), e.keys, nil, plans.keep, time.Second)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, n)
		assert.False(t, e.kept(t, b.OrgID, inB))
		for _, sid := range stuck {
			assert.True(t, e.kept(t, e.f.OrgID, sid))
		}
		if store.order[0] == e.f.OrgID {
			return
		}
	}
	t.Fatal("A never came first")
}

// TestRecordingRetentionTurns: two organizations with more than a page take
// turns, and a slow one, whose turns are cut off, still gets done.
func TestRecordingRetentionTurns(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	b := recEnv{pool: e.pool, sys: e.sys, store: e.store, f: dbtest.Seed(t, e.pool)}
	e.expiredMany(t)
	b.expiredMany(t)
	store := &slowStore{RecordingStore: e.store, org: e.f.OrgID, wait: 15 * time.Millisecond}
	n, err := session.ApplyRecordingRetentionTurns(t.Context(), e.pool, session.StaticStores(store, "fs"), e.keys, nil, plans.keep, time.Second)
	if err != nil { // the Delete that a turn cut off
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	assert.GreaterOrEqual(t, n, 480)
	counts, _ := e.retentionCounts(t)
	assert.Greater(t, len(counts), 3, "A was cut off")
	counts, rows := b.retentionCounts(t)
	assert.Equal(t, []int{100, 100, 50}, counts)
	assert.Zero(t, rows)
	last := map[uuid.UUID]int{}
	for i, org := range store.order {
		last[org] = i
	}
	assert.Less(t, slices.Index(store.order, e.f.OrgID), last[b.f.OrgID], "A does not wait for the end of B")
	assert.Less(t, slices.Index(store.order, b.f.OrgID), last[e.f.OrgID], "B does not wait for the end of A")
}
