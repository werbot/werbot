package session_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestRetentionHeldInOwnBucket: a hold and a date of a rule keep a recording in
// an own bucket, and nobody asks the bucket for its deletion.
func TestRetentionHeldInOwnBucket(t *testing.T) {
	a, b, p, ofA, ofB := twoBuckets(t)
	held, ruled, inB := a.old(t, p, bucketA, 1, "2 days"), a.old(t, p, bucketA, 1, "2 days"), b.old(t, p, bucketB, 1, "2 days")
	a.exec(t, "UPDATE recording SET retain_until = now() + interval '1 hour' WHERE session_id = $1", ruled.sid)
	a.keep1Day(t)
	b.keep1Day(t)
	hook, locks := &holdOrg{org: a.f.OrgID}, session.NewLocks()
	locks.Add(hook, off)
	requests := len(ofA.Lines())
	n, err := a.retain(t, p, locks)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "B")
	assert.Zero(t, inB.objects(ofB))
	assert.Len(t, ofA.Lines(), requests)
	key := p.own[a.f.OrgID].Key(a.f.OrgID, held.sid, 0)
	require.Len(t, hook.asked, 1)
	assert.Equal(t, key, hook.asked[0].Objects[0].Key, "the hook sees the real keys")

	hook.org = uuid.Nil
	n, err = a.retain(t, p, locks)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "released")
	assert.Zero(t, held.objects(ofA))
	assert.True(t, ruled.hasRecording(t))
	assert.Equal(t, 2, ruled.objects(ofA))
}

// holdOrg holds the recordings of org.
type holdOrg struct {
	fakeHook
	org   uuid.UUID
	asked []recordings.Recording
}

func (h *holdOrg) Held(_ context.Context, r recordings.Recording) (bool, error) {
	if r.OrgID == h.org {
		h.asked = append(h.asked, r)
	}
	return r.OrgID == h.org, nil
}

// TestRetentionOwnBucketRefuses: an own bucket that refuses every request, or
// answers none, keeps its recordings for the next pass. It costs one page or one
// turn, not the recordings of A in the storage of the installation, nor B, and
// it is no failure of the job.
func TestRetentionOwnBucketRefuses(t *testing.T) {
	for name, answer := range map[string]func(w http.ResponseWriter, stop <-chan struct{}) bool{
		"refuses": func(w http.ResponseWriter, _ <-chan struct{}) bool {
			fakes3.Error(w, http.StatusForbidden, "InvalidAccessKeyId")
			return true
		},
		"silent": func(_ http.ResponseWriter, stop <-chan struct{}) bool { <-stop; return true },
	} {
		t.Run(name, func(t *testing.T) {
			a, b, p, ofA, ofB := twoBuckets(t)
			warned := warnings(t)
			a.oldMany(t, bucketA, 250)
			a.old(t, p, "fs", 1, "2 days")
			inB := b.old(t, p, bucketB, 1, "2 days")
			a.keep1Day(t)
			b.keep1Day(t)
			stop := make(chan struct{})
			ofA.Intercept = func(w http.ResponseWriter, _ *http.Request) bool { return answer(w, stop) }
			requests := len(ofA.Lines())

			n, err := session.ApplyRecordingRetentionTurns(t.Context(), a.pool, p, a.keys, nil, nil, 2*time.Second)
			close(stop)
			require.NoError(t, err)
			assert.Equal(t, 2, n)
			assert.Equal(t, [2]int{250, 0}, [2]int{a.rows(t, bucketA), a.rows(t, "fs")})
			assert.Zero(t, inB.objects(ofB))
			assert.LessOrEqual(t, len(ofA.Lines())-requests, 100, "one page")
			lines, text := warned(a.f.OrgID)
			assert.Equal(t, 1, lines, text)

			ofA.Intercept = nil
			n, err = a.retain(t, p, nil)
			require.NoError(t, err)
			assert.Equal(t, 250, n)
		})
	}
}

// TestRetentionOwnBucketKeepsSome: recordings that the bucket itself keeps, more
// than a page of them, do not hold up the later ones in it.
func TestRetentionOwnBucketKeepsSome(t *testing.T) {
	a, b, p, ofA, ofB := twoBuckets(t)
	warned := warnings(t)
	first := a.old(t, p, bucketA, 1, "2 days")
	a.oldMany(t, bucketA, 120) // each has the object of first, which is locked
	key := p.own[a.f.OrgID].Key(a.f.OrgID, first.sid, 0)
	ofA.Find(key, "").Hold = true
	later := a.old(t, p, bucketA, 1, "36 hours")
	inB := b.old(t, p, bucketB, 1, "2 days")
	a.keep1Day(t)
	store := &refuseOlder{lockable: p, key: recordings.Object{Key: key, Version: ofA.Find(key, "").ID}, first: first.sid, not: later.sid}

	n, err := a.retain(t, store, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, later.hasRecording(t))
	assert.Zero(t, later.objects(ofA))
	assert.Equal(t, 121, a.rows(t, bucketA))
	assert.NotNil(t, ofA.Find(key, ""))
	assert.Equal(t, 2, inB.objects(ofB))
	lines, text := warned(a.f.OrgID)
	assert.Equal(t, 1, lines, text)
	assert.Contains(t, text, "AccessDenied")
}

// refuseOlder adds the locked object key to every deletion but that of not.
type refuseOlder struct {
	lockable
	key        recordings.Object
	first, not uuid.UUID // the recording of key, and the one that is not locked
}

func (s *refuseOlder) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	store, err := s.lockable.For(ctx, org, kind, enc)
	return refusingStore{store, s}, err
}

type refusingStore struct {
	session.RecordingStore
	s *refuseOlder
}

func (r refusingStore) Delete(ctx context.Context, org, sid uuid.UUID, objects []recordings.Object) error {
	if sid != r.s.not {
		return r.RecordingStore.Delete(ctx, org, r.s.first, []recordings.Object{r.s.key})
	}
	return r.RecordingStore.Delete(ctx, org, sid, objects)
}

// slowRefusal refuses each object of an own bucket after a while.
type slowRefusal struct{ lockable }

func (s slowRefusal) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	store, err := s.lockable.For(ctx, org, kind, enc)
	if b, ok := store.(lockableBucket); ok {
		return slowRefusingStore{b}, nil
	}
	return store, err
}

type slowRefusingStore struct{ session.RecordingStore }

func (slowRefusingStore) Delete(context.Context, uuid.UUID, uuid.UUID, []recordings.Object) error {
	time.Sleep(20 * time.Millisecond)
	return session.ErrRefused
}

// TestRetentionRefusalsUseUpTheTurn: refusals that fill a turn cost A that turn,
// not its recordings in the storage of the installation.
func TestRetentionRefusalsUseUpTheTurn(t *testing.T) {
	a, _, p, _, _ := twoBuckets(t)
	a.oldMany(t, bucketA, 90)
	inFS := a.old(t, p, "fs", 1, "2 days")
	a.keep1Day(t)
	n, err := session.ApplyRecordingRetentionTurns(t.Context(), a.pool, slowRefusal{p}, a.keys, nil, nil, 500*time.Millisecond)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, inFS.hasRecording(t))
	assert.Equal(t, 90, a.rows(t, bucketA))
}

// TestRetentionManyChunks: the limit is one of each request, not of all the
// deletions of a long recording.
func TestRetentionManyChunks(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	long := a.old(t, p, bucketA, 1, "2 days")
	a.exec(t, "UPDATE recording SET chunks = 2500 WHERE session_id = $1", long.sid)
	a.keep1Day(t)
	p.deadline = nil
	n, err := a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []int{1000, 1000, 501, 1}, ofA.DeleteSizes(), "the chunks and the manifest, then the chunk after the last one")
	assert.Equal(t, []bool{true, true, true, true}, p.deadline)
}

// TestRetentionOtherKindOfStorage: a recording in a kind of storage that the
// installation no longer has stays; v1.2.0 deleted its row and left the objects.
func TestRetentionOtherKindOfStorage(t *testing.T) {
	a, _, p, _, _ := twoBuckets(t)
	warned := warnings(t)
	inS3, inFS := a.old(t, p, "fs", 0, "2 days"), a.old(t, p, "fs", 0, "2 days")
	a.exec(t, "UPDATE recording SET store = 's3' WHERE session_id = $1", inS3.sid)
	a.keep1Day(t)
	n, err := a.retain(t, onlyKind{p, "fs"}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, inFS.hasRecording(t))
	assert.True(t, inS3.hasRecording(t))
	lines, text := warned(a.f.OrgID)
	assert.Equal(t, 1, lines, text)
}

// TestRetentionStopped: a pass that the server stops during a deletion reports
// it and drops no row of an object that may still be there.
func TestRetentionStopped(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	warned := warnings(t)
	due := a.old(t, p, bucketA, 1, "2 days")
	a.keep1Day(t)
	ctx, cancel := context.WithCancel(t.Context())
	ofA.Intercept = func(http.ResponseWriter, *http.Request) bool { cancel(); return true }
	n, err := session.ApplyRecordingRetention(ctx, a.pool, p, a.keys, nil, nil, time.Now(), nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, n)
	assert.True(t, due.hasRecording(t))
	lines, text := warned(a.f.OrgID)
	assert.Zero(t, lines, text)
}
