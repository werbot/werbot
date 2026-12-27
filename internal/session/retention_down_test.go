package session_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// silentStores are places whose own buckets in silent let each deletion run into
// its time limit, here at once. before is called first with the number of the
// deletion.
type silentStores struct {
	*places
	silent map[uuid.UUID]int // deletions asked for
	total  int
	before func(n int)
}

func (s *silentStores) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	store, err := s.places.For(ctx, org, kind, enc)
	if _, ok := s.silent[org]; ok && kind == bucketA {
		return silentStore{store, s}, err
	}
	return store, err
}

type silentStore struct {
	session.RecordingStore
	s *silentStores
}

func (b silentStore) Delete(_ context.Context, org, _ uuid.UUID, _ []recordings.Object) error {
	b.s.silent[org]++
	b.s.total++
	if b.s.before != nil {
		b.s.before(b.s.total)
	}
	return context.DeadlineExceeded
}

// TestRetentionSilentBuckets (Ruling T7b-d): own buckets that do not answer cost
// two requests each, and one job serves every other organization and store. One
// warning names each such organization at its first failure, so it is there too
// when the job is stopped later.
func TestRetentionSilentBuckets(t *testing.T) {
	for name, stopAt := range map[string]int{"whole job": 0, "stopped in a first request": 5, "stopped in a second request": 6} {
		t.Run(name, func(t *testing.T) {
			first, _, p, _ := twoOrgs(t)
			stores := &silentStores{places: p, silent: map[uuid.UUID]int{}}
			orgs := make([]recEnv, 9)
			for i := range orgs {
				e := first
				e.f = dbtest.Seed(t, e.pool)
				e.sid = e.f.StartSession(t, e.pool, e.f.MemberID)
				e.keep1Day(t)
				p.own[e.f.OrgID], _ = fakeBucket(t, bucketA)
				if i < 3 {
					e.oldMany(t, bucketA, 120)
					stores.silent[e.f.OrgID] = 0
				} else {
					e.old(t, p, bucketA, 1, "2 days")
				}
				e.old(t, p, "fs", 1, "2 days")
				orgs[i] = e
			}
			lines, reg := warnLines(t), metrics.NewRegistry()
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			stores.before = func(n int) {
				if n == stopAt {
					stop()
				}
			}
			n, err := session.ApplyRecordingRetention(ctx, first.pool, stores, first.keys, nil, nil, time.Now(), reg)
			if stopAt > 0 {
				require.ErrorIs(t, err, context.Canceled)
				told := toldOf(lines(), stores.silent)
				for org, requests := range stores.silent {
					assert.Equal(t, min(requests/2, 1), told[org], "told after its first failure: %d requests", requests)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 3+6*2, n)
			got := lines()
			assert.Len(t, got, 3)
			told := toldOf(got, stores.silent)
			for i, e := range orgs {
				silent := i < 3
				assert.Zero(t, e.rows(t, "fs"))
				assert.Equal(t, silent, e.rows(t, bucketA) == 120)
				assert.Equal(t, silent, told[e.f.OrgID] == 1)
				assert.Equal(t, silent, stores.silent[e.f.OrgID] == 2)
			}
			assert.Equal(t, `werbot_recording_retention_skipped_total{reason="failed"} 6`, skipped(t, reg, "failed"))
			assert.Equal(t, `werbot_recording_retention_skipped_total{reason="left_out"} 354`, skipped(t, reg, "left_out"))
		})
	}
}

// toldOf counts the lines that name each organization of orgs.
func toldOf(lines []string, orgs map[uuid.UUID]int) map[uuid.UUID]int {
	out := map[uuid.UUID]int{}
	for _, line := range lines {
		for org := range orgs {
			if strings.Contains(line, org.String()) {
				out[org]++
			}
		}
	}
	return out
}

// errSlow is the answer of a bucket that refuses at the end of the turn.
var errSlow = errors.New("slow")

// answers lets the deletions of an own bucket of A answer one after the other
// with errs, nil for a deletion that is done, and then go on.
type answers struct {
	lockable
	mu   sync.Mutex
	errs []error
	n    int
}

func (s *answers) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	store, err := s.lockable.For(ctx, org, kind, enc)
	return answering{store, s}, err
}

type answering struct {
	session.RecordingStore
	s *answers
}

func (a answering) Delete(ctx context.Context, org, sid uuid.UUID, objects []recordings.Object) error {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	var err error
	if a.s.n++; a.s.n <= len(a.s.errs) {
		err = a.s.errs[a.s.n-1]
	}
	switch err {
	case nil:
		return a.RecordingStore.Delete(ctx, org, sid, objects)
	case errSlow:
		<-ctx.Done()
		return session.ErrRefused
	}
	return err
}

// TestRetentionBucketIsDown: a bucket is left out after two failed requests, with
// refusals between them or not, while nothing was deleted. One failure among
// refusals, two after a deletion, or a turn used up after one, are a matter of
// their recordings: the later pages go.
func TestRetentionBucketIsDown(t *testing.T) {
	down, kept := context.DeadlineExceeded, session.ErrRefused
	for name, tc := range map[string]struct {
		errs            []error
		requests, stays int
	}{
		"two failures":                 {[]error{down, down}, 2, 150},
		"refusals between":             {[]error{down, kept, kept, down}, 4, 150},
		"one failure":                  {append([]error{down}, repeat(kept, 99)...), 150, 100},
		"deleted, then two failures":   {[]error{nil, nil, down, down, kept}, 150, 3},
		"deleted, then a slow refusal": {[]error{nil, errSlow}, 150, 1},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, p, _, _ := twoBuckets(t)
			a.oldMany(t, bucketA, 150)
			a.keep1Day(t)
			stores := &answers{lockable: p, errs: tc.errs}
			limit := time.Minute // no stall of the test database uses it up
			if slices.Contains(tc.errs, errSlow) {
				limit = 2 * time.Second // the bucket waits for the end of the turn
			}
			n, err := session.ApplyRecordingRetentionTurns(t.Context(), a.pool, stores, a.keys, nil, nil, limit)
			require.NoError(t, err)
			assert.Equal(t, 150-tc.stays, n)
			assert.Equal(t, tc.stays, a.rows(t, bucketA))
			assert.Equal(t, tc.requests, stores.n)
		})
	}
}

func repeat(err error, n int) []error {
	out := make([]error, n)
	for i := range out {
		out[i] = err
	}
	return out
}

// TestRetentionOutageInTheMiddle: one of the requests for a recording fails and
// the later ones would work. Its row stays with the objects that are left, and it
// does not block its bucket.
func TestRetentionOutageInTheMiddle(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	long := a.old(t, p, bucketA, 1, "2 days")
	other := a.old(t, p, bucketA, 1, "36 hours")
	a.exec(t, "UPDATE recording SET chunks = 2500 WHERE session_id = $1", long.sid)
	a.keep1Day(t)
	first := []byte(long.sid.String() + "/00000000.gz")
	ofA.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		if reqs := ofA.Requests(); !bytes.Contains(reqs[len(reqs)-1].Body, first) {
			return false
		}
		fakes3.Error(w, http.StatusForbidden, "InvalidAccessKeyId")
		return true
	}
	n, err := a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, other.hasRecording(t))
	assert.True(t, long.hasRecording(t))
	assert.Equal(t, 2, long.objects(ofA))
}

// TestRetentionTwoOwnBuckets: the recordings in an earlier own bucket stay, those
// in the present one go. The metric has each that stays once for a pass.
func TestRetentionTwoOwnBuckets(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	earlier, last := a.old(t, p, bucketA, 1, "10 days"), a.old(t, p, bucketA, 1, "36 hours")
	next, ofNext := fakeBucket(t, bucketB)
	p.own[a.f.OrgID] = next
	present := a.old(t, p, bucketB, 1, "2 days")
	a.oldMany(t, bucketB, 150)
	a.keep1Day(t)
	reg := metrics.NewRegistry()
	n, err := session.ApplyRecordingRetention(t.Context(), a.pool, p, a.keys, nil, nil, time.Now(), reg)
	require.NoError(t, err)
	assert.Equal(t, 151, n)
	assert.True(t, earlier.hasRecording(t) && last.hasRecording(t))
	assert.Equal(t, 2, earlier.objects(ofA))
	assert.False(t, present.hasRecording(t))
	assert.Zero(t, present.objects(ofNext))
	assert.Equal(t, `werbot_recording_retention_skipped_total{reason="left_out"} 2`, skipped(t, reg, "left_out"))
	a.exec(t, "UPDATE recording SET retain_until = now() + interval '1 hour' WHERE session_id = $1", last.sid)
	_, err = session.ApplyRecordingRetention(t.Context(), a.pool, p, a.keys, nil, nil, time.Now(), reg)
	require.NoError(t, err)
	assert.Equal(t, `werbot_recording_retention_skipped_total{reason="left_out"} 3`, skipped(t, reg, "left_out"), "also when nothing else is due")
}
