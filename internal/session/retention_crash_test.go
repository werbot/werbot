package session_test

import (
	"context"
	"io"
	"io/fs"
	"math"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
)

// crashed is a holdRig whose finished recording of three chunks a pass left marked after it
// had deleted the first objects of it.
func crashed(t *testing.T, objects int) *holdRig {
	t.Helper()
	r := newHoldRig(t)
	r.store.RecordingStore = newMemStore()
	gz, hashes := makeChunks(t, 3)
	r.ingestAll(t, gz, hashes)
	require.NoError(t, r.finish(t, 3, sumLen(gz), hashes[2]))
	r.lost(t)
	_, err := session.ApplyRecordingRetention(t.Context(), r.pool, session.StaticStores(&interrupted{RecordingStore: r.store, objects: objects}, "fs"),
		r.keys, r.locks, nil, r.clock(t).Add(month), nil)
	require.Error(t, err)
	deleting, incomplete := r.marks(t)
	require.True(t, deleting)
	require.False(t, incomplete)
	return r
}

// left is which of the three chunks the store has.
func (r *holdRig) left(t *testing.T) (chunks []int) {
	t.Helper()
	for seq := range 3 {
		if _, err := r.object(t, seq); err == nil {
			chunks = append(chunks, seq)
		} else {
			require.ErrorIs(t, err, fs.ErrNotExist)
		}
	}
	return chunks
}

// TestRetentionCrashWithoutHold: the pass after a crash finishes the deletion.
func TestRetentionCrashWithoutHold(t *testing.T) {
	for _, objects := range []int{0, 1, 4} { // of 3 chunks and the manifest
		r := crashed(t, objects)
		assert.Equal(t, 1, r.inAMonth(t, r.store, r.locks))
		assert.False(t, r.hasRecording(t))
		assert.Empty(t, r.left(t))
		assert.Zero(t, r.incompleteEvents(t, r.f.OrgID))
	}
}

// TestRetentionCrashThenHold: a hold that comes after a crash in the middle of the
// objects keeps the rest. The hold does not count the recording, and whoever looks sees that
// it is not whole: the session, the check of the chain, and one event in the audit
// log of its organization. A pass that may still run is left alone. After the release the
// rest goes.
func TestRetentionCrashThenHold(t *testing.T) {
	r := crashed(t, 1)
	assert.False(t, r.setHold(t, r.f.OrgID, r.sid), "counted as whole")
	assert.Zero(t, r.inAMonth(t, r.store, r.locks))
	deleting, incomplete := r.marks(t)
	assert.True(t, deleting && !incomplete, "the mark can be that of a pass that deletes now")

	r.later(t)
	for range 2 {
		assert.Zero(t, r.inAMonth(t, r.store, r.locks))
		assert.Equal(t, []int{1, 2}, r.left(t), "the rest")
		deleting, incomplete = r.marks(t)
		assert.True(t, !deleting && incomplete)
		assert.Equal(t, 1, r.incompleteEvents(t, r.f.OrgID), "once")
	}
	assert.Zero(t, r.incompleteEvents(t, r.b.OrgID))
	assert.False(t, r.setHold(t, r.f.OrgID, r.sid), "counted as whole")
	owner := *r.as(r.f.OwnerID)
	s, err := session.New(r.pool).GetSession(t.Context(), owner, r.sid)
	require.NoError(t, err)
	assert.True(t, s.Incomplete)
	v, err := r.rec.Verify(t.Context(), owner, r.sid)
	require.NoError(t, err)
	assert.Equal(t, session.Verification{Reason: session.ReasonChunkMissing}, v)
	res := r.replay(t, &owner, castPath(r.sid))
	assert.Equal(t, http.StatusOK, res.Code)
	assert.Equal(t, "false", res.Header().Get("X-Werbot-Recording-Verified"))

	r.release(t)
	assert.Equal(t, 1, r.inAMonth(t, r.store, r.locks))
	assert.False(t, r.hasRecording(t))
	assert.Empty(t, r.left(t))
}

// TestRetentionCrashBeforeFirstObject: a recording that lost nothing is whole again when it
// has to stay: for a hold, for the check, and for the gateway.
func TestRetentionCrashBeforeFirstObject(t *testing.T) {
	r := crashed(t, 0)
	r.setHold(t, r.f.OrgID, r.sid)
	r.later(t)
	assert.Zero(t, r.inAMonth(t, r.store, r.locks))
	deleting, incomplete := r.marks(t)
	assert.False(t, deleting || incomplete)
	assert.Zero(t, r.incompleteEvents(t, r.f.OrgID))
	assert.True(t, r.setHold(t, r.f.OrgID, r.sid))
	v, err := r.rec.Verify(t.Context(), *r.as(r.f.OwnerID), r.sid)
	require.NoError(t, err)
	assert.True(t, v.Verified)
}

// TestRetentionCrashThenLonger: a recording that is not due any more, because the
// organization keeps recordings for ever now, stays as after a hold.
func TestRetentionCrashThenLonger(t *testing.T) {
	r := crashed(t, 2)
	r.later(t)
	r.exec(t, "UPDATE org_setting SET recording_retention = NULL")
	assert.Zero(t, r.inAMonth(t, r.store, r.locks))
	assert.Equal(t, []int{2}, r.left(t))
	deleting, incomplete := r.marks(t)
	assert.True(t, !deleting && incomplete)
	assert.Equal(t, 1, r.incompleteEvents(t, r.f.OrgID))
}

// TestRetentionCrashThenRest: the gateway can send the rest of a recording that lost its
// first chunk and stays.
func TestRetentionCrashThenRest(t *testing.T) {
	r := newHoldRig(t)
	r.store.RecordingStore = newMemStore()
	gz, hashes := makeChunks(t, 3)
	r.ingestAll(t, gz[:2], hashes)
	r.lost(t)
	_, err := session.ApplyRecordingRetention(t.Context(), r.pool, session.StaticStores(&interrupted{RecordingStore: r.store, objects: 1}, "fs"),
		r.keys, r.locks, nil, r.clock(t).Add(month), nil)
	require.Error(t, err)
	r.setHold(t, r.f.OrgID, r.sid)
	r.later(t)
	assert.Zero(t, r.inAMonth(t, r.store, r.locks))
	require.NoError(t, r.ingest(t, 2, hashes[2], gz[2]))
	require.NoError(t, r.finish(t, 3, sumLen(gz), hashes[2]))
	assert.Equal(t, []int{1, 2}, r.left(t))
	_, incomplete := r.marks(t)
	assert.True(t, incomplete)
}

// TestRetentionMarkTaken: a pass that took so long that another one found its mark stale
// and kept the rest does not delete the row: whoever set a hold sees what became of it.
func TestRetentionMarkTaken(t *testing.T) {
	r := newHoldRig(t)
	r.record3(t)
	r.lost(t)
	store := &interrupted{RecordingStore: r.store, objects: math.MaxInt, then: func() {
		r.setHold(t, r.f.OrgID, r.sid)
		r.exec(t, "UPDATE recording SET deleting_at = NULL, incomplete_at = now()")
	}}
	assert.Zero(t, r.inAMonth(t, store, r.locks))
	_, incomplete := r.marks(t)
	assert.True(t, incomplete)
}

// TestRetentionMarkRenewed: when the hold is released while a run looks at the rest of a
// recording and another run marks it again, that mark stays: objects go at that moment.
func TestRetentionMarkRenewed(t *testing.T) {
	r := crashed(t, 0)
	r.setHold(t, r.f.OrgID, r.sid)
	r.later(t)
	looked := false
	store := &lookedAt{RecordingStore: r.store, then: func() {
		looked = true
		r.exec(t, "UPDATE recording SET deleting_at = now()")
	}}
	assert.Zero(t, r.inAMonth(t, store, r.locks))
	assert.True(t, looked)
	deleting, incomplete := r.marks(t)
	assert.True(t, deleting && !incomplete)
}

// lookedAt runs then before the first chunk is read.
type lookedAt struct {
	session.RecordingStore
	then func()
	once sync.Once
}

func (s *lookedAt) Get(ctx context.Context, org, sid uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	s.once.Do(s.then)
	return s.RecordingStore.Get(ctx, org, sid, seq, version)
}
