package session_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// noKeyed are places whose own buckets refuse deletions by key while denied, as
// S3 does without the right s3:DeleteObject; those of a version go on.
type noKeyed struct {
	lockable
	denied bool
}

func (s *noKeyed) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	store, err := s.lockable.For(ctx, org, kind, enc)
	if b, ok := store.(lockableBucket); ok {
		return noKeyedStore{b, s}, nil
	}
	return store, err
}

type noKeyedStore struct {
	session.RecordingStore
	s *noKeyed
}

func (n noKeyedStore) Delete(ctx context.Context, org, sid uuid.UUID, objects []recordings.Object) (refused error) {
	var allowed []recordings.Object
	for _, o := range objects {
		if n.s.denied && o.Version == "" {
			refused = session.ErrRefused
		} else {
			allowed = append(allowed, o)
		}
	}
	if err := n.RecordingStore.Delete(ctx, org, sid, allowed); err != nil {
		return err
	}
	return refused
}

// TestRetentionWithoutRightToDeleteByKey: the chunk after the last one is deleted
// by key, which needs another right than a version. Without it the versions go
// and the rows stay, more than a page of them, pass after pass; they hold up
// neither the other recordings of A nor B. With the right back the next pass
// finishes them.
func TestRetentionWithoutRightToDeleteByKey(t *testing.T) {
	a, b, p, ofA, ofB := twoBuckets(t)
	a.oldMany(t, bucketA, 120)
	due := a.old(t, p, bucketA, 1, "2 days")
	a.keep1Day(t)
	b.keep1Day(t)
	stores := &noKeyed{lockable: p, denied: true}
	for range 2 {
		inFS, inB := a.old(t, p, "fs", 1, "36 hours"), b.old(t, p, "fs", 1, "36 hours")
		n, err := a.retain(t, stores, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, n)
		assert.False(t, inFS.hasRecording(t) || inB.hasRecording(t))
		assert.Zero(t, due.objects(ofA))
		assert.Equal(t, 121, a.rows(t, bucketA))
	}
	stores.denied = false
	inB := b.old(t, p, bucketB, 1, "1 hour")
	n, err := a.retain(t, stores, nil)
	require.NoError(t, err)
	assert.Equal(t, 121, n)
	assert.Zero(t, a.rows(t, bucketA))
	assert.Equal(t, 2, inB.objects(ofB))
}

// TestRetentionKeptGetsNoDeleteMarkers: while a version of a recording is locked
// nothing is deleted by key, which would add a delete marker to a versioned
// bucket in each pass. The deletion by key follows once the versions are gone.
func TestRetentionKeptGetsNoDeleteMarkers(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	due := a.old(t, p, bucketA, 1, "2 days")
	a.keep1Day(t)
	lock := ofA.Find(p.own[a.f.OrgID].Key(a.f.OrgID, due.sid, 0), "")
	lock.Hold = true
	byKey := func() (n int) {
		for _, r := range ofA.Requests() {
			if r.Line == "POST /werbot-test" || r.Line == "POST /werbot-test/" {
				n += bytes.Count(r.Body, []byte("<Key>")) - bytes.Count(r.Body, []byte("<VersionId>"))
			}
		}
		return n
	}
	for range 2 {
		n, err := a.retain(t, p, nil)
		require.NoError(t, err)
		assert.Zero(t, n)
	}
	assert.Len(t, ofA.DeleteSizes(), 2, "positive control: each pass asked")
	assert.Zero(t, byKey())
	lock.Hold = false
	n, err := a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, byKey())
	assert.Zero(t, due.objects(ofA))
}
