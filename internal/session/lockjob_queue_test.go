package session_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk/recordings"
)

// slowLock is a hook that waits for the bucket of the organization slow until release.
type slowLock struct {
	fakeHook
	slow           uuid.UUID
	asked, release chan struct{}
}

func (h *slowLock) OnFinish(_ context.Context, r recordings.Recording) (time.Time, error) {
	if r.OrgID == h.slow {
		h.asked <- struct{}{}
		<-h.release
	}
	return h.until, nil
}

// lockRig are organization A with an own bucket and B in the storage of the
// installation, on one server whose client is not started.
type lockRig struct {
	a, b    recEnv
	places  *places
	client  *ingestEnv
	hook    *slowLock
	release func()
}

func newLockRig(t *testing.T) *lockRig {
	t.Helper()
	a, b, p, _ := twoOrgs(t)
	p.own[a.f.OrgID] = ownBucket{recstore.NewFS(t.TempDir()), bucketA}
	hook, locks := &slowLock{fakeHook: fakeHook{until: time.Now().Add(time.Hour)}, slow: a.f.OrgID, asked: make(chan struct{}, 8), release: make(chan struct{})}, session.NewLocks()
	locks.Add(hook, on)
	workers, logger := river.NewWorkers(), slog.New(slog.DiscardHandler)
	client, err := jobs.NewClient(a.pool, workers, session.RegisterRecordingJobs(workers, a.pool, p, a.keys, locks, nil, nil, logger), logger)
	require.NoError(t, err)
	a.rec = session.NewRecordings(a.pool, p, a.keys, a.signer, client, locks)
	b.rec = a.rec
	return &lockRig{a: a, b: b, places: p, client: &ingestEnv{recEnv: a, client: client}, hook: hook, release: sync.OnceFunc(func() { close(hook.release) })}
}

// lockQueue is the queue of the one recording.lock job of the recording of e.
func (e recEnv) lockQueue(t *testing.T) string {
	t.Helper()
	var queues []string
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT coalesce(array_agg(queue), '{}') FROM river_job
		WHERE kind = 'recording.lock' AND args->>'session_id' = $1`, e.sid.String()).Scan(&queues))
	require.Len(t, queues, 1)
	return queues[0]
}

// another is e with one more session.
func (e recEnv) another(t *testing.T) recEnv {
	t.Helper()
	e.sid = e.f.StartSession(t, e.pool, e.f.MemberID)
	return e
}

func (e recEnv) waitLocked(t *testing.T, msg string) {
	t.Helper()
	require.Eventually(t, func() bool { return e.lockedUntil(t) != nil }, 15*time.Second, 20*time.Millisecond, msg)
}

// TestRecordingLockQueue: the lock of a recording in an own bucket has a queue of its
// own. One that an older server queued with the others is worked there, and the same
// recording never has two jobs.
func TestRecordingLockQueue(t *testing.T) {
	r := newLockRig(t)
	r.release()
	old := r.a.another(t)
	for _, e := range []recEnv{r.a, r.b, old} {
		e.oneChunk(t)
	}
	assert.Equal(t, "recordings_own", r.a.lockQueue(t))
	assert.Equal(t, "recordings", r.b.lockQueue(t))

	old.exec(t, "UPDATE river_job SET queue = 'recordings' WHERE args->>'session_id' = $1", old.sid.String())
	gz, hashes := makeChunks(t, 1)
	require.NoError(t, old.finish(t, 1, sumLen(gz), hashes[0]), "the gateway repeats the end")
	res, err := r.client.client.Insert(t.Context(), session.RecordingLockArgs{OrgID: old.f.OrgID, SessionID: old.sid}, nil)
	require.NoError(t, err)
	assert.True(t, res.UniqueSkippedAsDuplicate)
	assert.Equal(t, "recordings", old.lockQueue(t))

	r.client.start(t)
	for _, e := range []recEnv{r.a, r.b, old} {
		e.waitLocked(t, "a job is left in "+e.lockQueue(t))
	}
}

// TestSlowOwnBucketLeavesLocks: as many locks as a queue has workers hang in the own
// bucket of A; that of B in the storage of the installation is done meanwhile.
func TestSlowOwnBucketLeavesLocks(t *testing.T) {
	r := newLockRig(t)
	second := r.a.another(t)
	r.a.oneChunk(t)
	second.oneChunk(t)
	r.client.start(t)
	t.Cleanup(r.release) // before the client stops
	<-r.hook.asked
	<-r.hook.asked
	r.b.oneChunk(t)
	r.b.waitLocked(t, "the bucket of A holds up the lock of B")
	assert.Nil(t, r.a.lockedUntil(t))
	assert.Nil(t, second.lockedUntil(t))
	r.release()
	r.a.waitLocked(t, "the first lock of A")
	second.waitLocked(t, "the second lock of A")
}

// TestSlowOwnBucketLeavesOtherOwn: an organization has two of the four workers for own
// buckets. Its third lock waits, that of B in its own bucket is done meanwhile.
func TestSlowOwnBucketLeavesOtherOwn(t *testing.T) {
	r := newLockRig(t)
	r.places.own[r.b.f.OrgID] = ownBucket{recstore.NewFS(t.TempDir()), bucketB}
	slow := []recEnv{r.a, r.a.another(t), r.a.another(t)}
	for _, e := range slow {
		e.oneChunk(t)
	}
	r.client.start(t)
	t.Cleanup(r.release) // before the client stops
	<-r.hook.asked
	<-r.hook.asked
	r.b.oneChunk(t)
	assert.Equal(t, "recordings_own", r.b.lockQueue(t))
	r.b.waitLocked(t, "the bucket of A holds up the lock of B in its own bucket")
	assert.Empty(t, r.hook.asked, "a third lock of A runs")
	r.release()
	for _, e := range slow {
		e.waitLocked(t, "a lock of A")
	}
}
