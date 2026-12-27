package session_test

import (
	"context"
	"io/fs"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
)

// TestRetentionHoldAfterQuestion: a legal hold that is set after the question for it and
// before the first object goes keeps the recording, also when there is a hold with the
// same window on somebody else. So does a hold that is being set, for that pass, and a change
// of any hold of the organization. A hold of B does not.
func TestRetentionHoldAfterQuestion(t *testing.T) {
	for name, tc := range map[string]struct {
		meanwhile  func(t *testing.T, r *holdRig) (end func())
		kept, next bool // by that pass, and by the one after it
	}{
		"set": {func(t *testing.T, r *holdRig) func() {
			assert.True(t, r.setHold(t, r.f.OrgID, r.sid), "it counts the recording")
			return nil
		}, true, true},
		"of another session is released": {func(t *testing.T, r *holdRig) func() { r.release(t); return nil }, true, false},
		"is being set": {func(t *testing.T, r *holdRig) func() {
			tx, err := r.sys.Begin(t.Context())
			require.NoError(t, err)
			_, err = tx.Exec(t.Context(), insertHold, r.f.OrgID, r.sid)
			require.NoError(t, err)
			return func() { require.NoError(t, tx.Rollback(t.Context())) }
		}, true, false},
		"of B is set": {func(t *testing.T, r *holdRig) func() { r.setHold(t, r.b.OrgID, r.sid); return nil }, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newHoldRig(t)
			r.record3(t)
			r.lost(t)
			r.setHold(t, r.f.OrgID, uuid.New())
			var end func()
			r.asked = func() { end = tc.meanwhile(t, r) }
			store := &deleteLog{RecordingStore: r.store}
			r.inAMonth(t, store, r.locks)
			if end != nil {
				end()
			}
			assert.Equal(t, tc.kept, r.hasRecording(t))
			if !tc.kept {
				return
			}
			assert.Empty(t, store.objects)
			deleting, incomplete := r.marks(t)
			assert.False(t, deleting || incomplete)
			r.inAMonth(t, r.store, r.locks)
			assert.Equal(t, tc.next, r.hasRecording(t))
		})
	}
}

// TestRetentionHoldDuringDelete: once the first object can be gone, whoever sets a hold
// does not wait for the store, and the hold does not count the recording. What the gateway
// sends in that time is refused for now, and for good when the recording is gone; nothing
// of it lies in the store then, also not of a chunk whose transaction fails.
func TestRetentionHoldDuringDelete(t *testing.T) {
	r := newHoldRig(t)
	gz, hashes := makeChunks(t, 2)
	require.NoError(t, r.ingest(t, 0, hashes[0], gz[0]))
	r.lost(t)
	store := &interrupted{RecordingStore: r.store, objects: math.MaxInt, then: func() {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		whole, err := r.hold(ctx, r.f.OrgID, r.sid)
		require.NoError(t, err, "it does not wait for the store")
		assert.False(t, whole)
		require.ErrorIs(t, r.ingest(t, 1, hashes[1], gz[1]), apperr.ErrResourceExhausted)
		require.ErrorIs(t, r.finish(t, 1, int64(len(gz[0])), hashes[0]), apperr.ErrResourceExhausted)
		require.ErrorIs(t, r.ingest(t, 0, hashes[0], gz[0]), apperr.ErrAlreadyExists, "a repeat is one as before")
	}}
	assert.Equal(t, 1, r.inAMonth(t, store, r.locks))
	assert.False(t, r.hasRecording(t))
	require.ErrorIs(t, r.ingest(t, 1, hashes[1], gz[1]), apperr.ErrFailedPrecondition)
	for seq := range 2 {
		_, err := r.object(t, seq)
		require.ErrorIs(t, err, fs.ErrNotExist)
	}
}

// TestRetentionWaitsForNoWriter: a recording that gets a chunk at the moment it would be
// marked stays for that pass, which does not wait for it.
func TestRetentionWaitsForNoWriter(t *testing.T) {
	r := newHoldRig(t)
	gz, hashes := makeChunks(t, 2)
	require.NoError(t, r.ingest(t, 0, hashes[0], gz[0]))
	r.lost(t)
	writes, goOn := make(chan struct{}), make(chan struct{})
	r.store.RecordingStore = &slowPut{RecordingStore: r.store.RecordingStore, writes: writes, goOn: goOn}
	done := make(chan error, 1)
	go func() {
		done <- r.rec.IngestChunk(t.Context(), r.f.OrgID, r.f.InstanceID, r.sid, 1, hashes[1], gz[1])
	}()
	<-writes
	store := &deleteLog{RecordingStore: r.store}
	assert.Zero(t, r.inAMonth(t, store, r.locks))
	assert.Empty(t, store.objects)
	close(goOn)
	require.NoError(t, <-done)
	assert.Equal(t, 1, r.inAMonth(t, store, r.locks))
	_, err := r.object(t, 1)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

type slowPut struct {
	session.RecordingStore
	writes, goOn chan struct{}
}

func (s *slowPut) Put(ctx context.Context, org, sid uuid.UUID, seq int, gz []byte) (string, error) {
	close(s.writes)
	<-s.goOn
	return s.RecordingStore.Put(ctx, org, sid, seq, gz)
}

// TestRetentionTwoServers: two servers delete the same recordings while holds are set on
// them. A hold that counted its recording as whole when it was set finds it whole at the
// end; the others go, whoever deletes them. No recording is left half.
func TestRetentionTwoServers(t *testing.T) {
	r := newHoldRig(t)
	const n = 60
	sids := make([]uuid.UUID, n)
	for i := range sids {
		sids[i] = r.recorded(t, r.f, "1 hour")
	}
	counted := make([]bool, n)
	var all sync.WaitGroup
	for range 2 {
		all.Go(func() {
			_, err := session.ApplyRecordingRetention(t.Context(), r.pool, session.StaticStores(r.store, "fs"), r.keys, r.locks, nil, time.Now().Add(month), nil)
			assert.NoError(t, err)
		})
	}
	for i := range sids {
		if i%3 == 0 {
			continue // without a hold
		}
		all.Go(func() {
			time.Sleep(time.Duration(i) * 5 * time.Millisecond)
			whole, err := r.hold(t.Context(), r.f.OrgID, sids[n-1-i])
			assert.NoError(t, err)
			counted[n-1-i] = whole
		})
	}
	all.Wait()
	kept := 0
	for i, sid := range sids {
		if counted[i] {
			kept++
			assert.True(t, r.kept(t, r.f.OrgID, sid), "a hold counted it")
		}
	}
	t.Logf("%d of %d recordings were counted by a hold", kept, n)
	assert.Positive(t, kept)
	r.inAMonth(t, r.store, r.locks)
	var marked, left int
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE deleting_at IS NOT NULL OR incomplete_at IS NOT NULL), count(*) FROM recording WHERE org_id = $1", r.f.OrgID).Scan(&marked, &left))
	assert.Zero(t, marked)
	assert.Equal(t, kept, left)
}

// TestRetentionTurnOverAtQuestion: when the turn of the organization ends while the holds
// are asked for a recording, the next turn begins with that recording. No error.
func TestRetentionTurnOverAtQuestion(t *testing.T) {
	r := newHoldRig(t)
	first, second := r.recorded(t, r.f, "41 days"), r.recorded(t, r.f, "40 days")
	calls := 0
	r.locks.WithHolds(func(ctx context.Context, tx pgx.Tx, org uuid.UUID, lock bool) (string, error) {
		if calls++; calls == 3 { // two calls for each recording
			assert.True(t, r.kept(t, r.f.OrgID, second))
			<-ctx.Done()
		}
		return orglife.HoldsOf(ctx, tx, org, lock)
	})
	n, err := session.ApplyRecordingRetentionTurns(t.Context(), r.pool, session.StaticStores(r.store, "fs"), r.keys, r.locks, nil, time.Second)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.False(t, r.kept(t, r.f.OrgID, first) || r.kept(t, r.f.OrgID, second))
}
