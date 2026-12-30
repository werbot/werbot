package session_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

const markOld = "UPDATE recording SET deleting_at = now() - interval '1 day' WHERE session_id = $1"

// TestRetentionRestDamaged: a chunk that does not open is there, so a recording with a
// stale mark is whole, also one with more chunks behind it than are read at once.
func TestRetentionRestDamaged(t *testing.T) {
	r := newHoldRig(t)
	r.keeps(t, 12)
	r.lost(t)
	r.exec(t, markOld, r.sid)
	r.setHold(t, r.f.OrgID, r.sid)
	r.delayed().answer = func(seq int) (io.ReadCloser, error) {
		if seq == 1 {
			return io.NopCloser(strings.NewReader("damaged")), nil
		}
		return nil, nil
	}
	pass := make(chan error, 1)
	go func() {
		_, err := session.ApplyRecordingRetentionTurns(t.Context(), r.pool, session.StaticStores(r.store, "fs"), r.keys, r.locks, nil, 20*time.Second)
		pass <- err
	}()
	select {
	case err := <-pass:
		require.NoError(t, err)
	case <-time.After(time.Minute):
		t.Fatal("the pass does not end")
	}
	deleting, incomplete := r.marks(t)
	assert.False(t, deleting || incomplete)
}

// TestRetentionRestInOwnBucket: an own bucket of A that cannot be read keeps the mark, with
// one warning. It is no failure of the job, and the recording of B goes.
func TestRetentionRestInOwnBucket(t *testing.T) {
	a, b, p, ofA, _ := twoBuckets(t)
	warned := warnings(t)
	held, inB := a.old(t, p, bucketA, 1, "2 days"), b.old(t, p, bucketB, 1, "2 days")
	a.exec(t, markOld, held.sid)
	a.keep1Day(t)
	b.keep1Day(t)
	locks := session.NewLocks()
	locks.Add(&holdOrg{org: a.f.OrgID}, off)
	ofA.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Error(w, http.StatusForbidden, "InvalidAccessKeyId")
		return true
	}
	marked := func() (marked bool) {
		require.NoError(t, a.sys.QueryRow(t.Context(), "SELECT deleting_at IS NOT NULL FROM recording WHERE session_id = $1", held.sid).Scan(&marked))
		return marked
	}
	n, err := a.retain(t, p, locks)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, inB.hasRecording(t))
	assert.True(t, marked())
	lines, text := warned(a.f.OrgID)
	assert.Equal(t, 1, lines, text)

	ofA.Intercept = nil
	_, err = a.retain(t, p, locks)
	require.NoError(t, err)
	assert.False(t, marked())
}

// silentFor answers no download of the recordings of it.
type silentFor struct {
	session.RecordingStore
	of map[uuid.UUID]bool
}

func (s silentFor) Get(ctx context.Context, org, sid uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	if s.of[sid] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.RecordingStore.Get(ctx, org, sid, seq, version)
}

// TestRetentionRestTakesHalfATurn: held recordings with a stale mark whose chunks take too
// long do not keep the later ones of the organization from their deletion.
func TestRetentionRestTakesHalfATurn(t *testing.T) {
	r := newHoldRig(t)
	silent := silentFor{r.store, map[uuid.UUID]bool{}}
	for _, ago := range []string{"50 days", "49 days"} {
		sid := r.recorded(t, r.f, ago)
		silent.of[sid] = true
		r.setHold(t, r.f.OrgID, sid)
		r.exec(t, markOld, sid)
	}
	due := r.recorded(t, r.f, "40 days")
	n, err := session.ApplyRecordingRetentionTurns(t.Context(), r.pool, session.StaticStores(silent, "fs"), r.keys, r.locks, nil, 4*time.Second)
	require.Error(t, err, "the mark stays")
	assert.Equal(t, 1, n)
	assert.False(t, r.kept(t, r.f.OrgID, due))
}

// deafStore takes 150 ms for each download and does not look at the context, as a slow file
// system.
type deafStore struct{ session.RecordingStore }

func (s deafStore) Get(_ context.Context, org, sid uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	time.Sleep(150 * time.Millisecond)
	if seq == 0 {
		return io.NopCloser(strings.NewReader("damaged")), nil
	}
	return s.RecordingStore.Get(context.Background(), org, sid, seq, version)
}

// TestRetentionRestInSlowFiles: the half turn also ends for a storage that does not look at
// the context, when the chunks are read one by one.
func TestRetentionRestInSlowFiles(t *testing.T) {
	r := newHoldRig(t)
	r.keeps(t, 40)
	r.lost(t)
	r.exec(t, "UPDATE session SET started_at = now() - interval '60 days', ended_at = now() - interval '50 days' WHERE id = $1", r.sid)
	r.exec(t, markOld, r.sid)
	r.setHold(t, r.f.OrgID, r.sid)
	due := r.recorded(t, r.f, "40 days")
	n, err := session.ApplyRecordingRetentionTurns(t.Context(), r.pool, session.StaticStores(deafStore{r.store}, "fs"), r.keys, r.locks, nil, 4*time.Second)
	require.ErrorContains(t, err, "context deadline exceeded", "the mark stays")
	assert.Equal(t, 1, n)
	assert.False(t, r.kept(t, r.f.OrgID, due))
	deleting, incomplete := r.marks(t)
	assert.True(t, deleting && !incomplete)
}
