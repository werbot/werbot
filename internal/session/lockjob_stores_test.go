package session_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

func (e recEnv) lockedUntil(t *testing.T) *time.Time {
	t.Helper()
	return (&lockEnv{recEnv: e}).retainUntil(t)
}

// TestFindKeysPerRecording: the objects of a recording carry the names they have
// in its store. A recording in a bucket that is not set is found too, so that a
// hold keeps it, under names that nobody can lock, with one warning. Only a
// failing database fails the search.
func TestFindKeysPerRecording(t *testing.T) {
	a, b, p, ofA, _ := twoBuckets(t)
	warned := warnings(t)
	plain, sealed, own := a.old(t, p, "fs", 0, "3 days"), a.old(t, p, "fs", 1, "2 days"), a.old(t, p, bucketA, 1, "1 day")
	b.old(t, p, bucketB, 1, "1 day")
	keys := func() map[uuid.UUID][]recordings.Object {
		t.Helper()
		found, err := a.rec.Find(t.Context(), a.f.OrgID, recordings.Filter{UserIDs: []uuid.UUID{a.f.MemberID, b.f.MemberID}})
		require.NoError(t, err)
		out := map[uuid.UUID][]recordings.Object{}
		for _, r := range found {
			out[r.SessionID] = r.Objects
		}
		return out
	}
	named := func(e recEnv, prefix string, versions ...string) []recordings.Object {
		return []recordings.Object{{Key: prefix + session.ChunkKey(a.f.OrgID, e.sid, 0), Version: versions[0]},
			{Key: prefix + session.ManifestKey(a.f.OrgID, e.sid), Version: versions[1]}}
	}
	got := keys()
	assert.Equal(t, map[uuid.UUID][]recordings.Object{
		plain.sid: named(plain, "", "", ""), sealed.sid: named(sealed, "orgs/", "", ""), own.sid: named(own, "pre/", got[own.sid][0].Version, got[own.sid][1].Version),
	}, got)
	for _, o := range got[own.sid] {
		assert.NotNil(t, ofA.Find(o.Key, o.Version), "%v is in the bucket", o)
	}
	lines, text := warned(a.f.OrgID)
	assert.Zero(t, lines, text)

	more := a.old(t, p, bucketA, 1, "1 day")
	inOther := a.old(t, p, "fs", 1, "1 day")
	a.exec(t, "UPDATE recording SET store = $2 WHERE session_id = $1", inOther.sid, bucketB)
	delete(p.own, a.f.OrgID)
	got = keys()
	assert.Len(t, got, 5)
	assert.Equal(t, session.ChunkKey(a.f.OrgID, more.sid, 0), got[more.sid][0].Key)
	assert.Equal(t, named(sealed, "orgs/", "", ""), got[sealed.sid])
	lines, text = warned(a.f.OrgID)
	assert.Equal(t, 1, lines, text)

	p.failing, p.fail = "For", fmt.Errorf("settings: %w", &pgconn.PgError{Message: "down"})
	_, err := a.rec.Find(t.Context(), a.f.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{own.sid}})
	require.ErrorContains(t, err, "down")
}

// TestLockJobUsesRecordingStore: the hook gets the objects of the store that the
// recording lies in. While that cannot be used, no hook is asked, nothing is
// marked and the job waits; with the bucket back it locks. A lost data key does
// not matter in the storage of the installation: the lock protects what the key
// may open again. B is locked all the same.
func TestLockJobUsesRecordingStore(t *testing.T) {
	a, b, p, ofA, _ := twoBuckets(t)
	warned := warnings(t)
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	hook, locks := &fakeHook{until: until}, session.NewLocks()
	locks.Add(hook, on)
	own, inB, sealed := a.old(t, p, bucketA, 1, "1 day"), b.old(t, p, bucketB, 1, "1 day"), a.old(t, p, "fs", 1, "1 day")
	run := func(e recEnv) error {
		return session.WorkRecordingLock(t.Context(), a.pool, p, locks, e.f.OrgID, e.sid)
	}
	bucket, requests := p.own[a.f.OrgID], len(ofA.Lines())

	for name, change := range map[string]func(){
		"removed": func() { delete(p.own, a.f.OrgID) },
		"another": func() { p.own[a.f.OrgID] = ownBucket{bucket.Bucket, bucketB} },
		"secret":  func() { p.failing, p.fail = "For", fmt.Errorf("secret: %w", orgkey.ErrNoKey) },
	} {
		change()
		snooze, ok := errors.AsType[*river.JobSnoozeError](run(own))
		require.True(t, ok, "%s: the job waits and is not used up", name)
		assert.Equal(t, time.Hour, snooze.Duration)
		assert.Nil(t, own.lockedUntil(t))
		lines, text := warned(a.f.OrgID)
		assert.Equal(t, 1, lines, text)
		p.own[a.f.OrgID], p.failing = bucket, ""
	}
	assert.Empty(t, hook.finishes(), "no hook is asked")
	assert.Len(t, ofA.Lines(), requests)
	p.failing, p.fail = "For", fmt.Errorf("settings: %w", &pgconn.PgError{Message: "down"})
	err := run(own)
	require.ErrorContains(t, err, "down")
	_, ok := errors.AsType[*river.JobSnoozeError](err)
	assert.False(t, ok, "repeated soon")
	p.failing = ""

	a.breakKey(t, badKeys["lost"])
	for _, e := range []recEnv{inB, sealed, own} {
		require.NoError(t, run(e))
		require.NotNil(t, e.lockedUntil(t))
		assert.True(t, until.Equal(*e.lockedUntil(t)))
	}
	got := hook.finishes()
	require.Len(t, got, 3)
	assert.Equal(t, "pre/"+session.ChunkKey(b.f.OrgID, inB.sid, 0), got[0].Objects[0].Key)
	assert.Equal(t, "orgs/"+session.ChunkKey(a.f.OrgID, sealed.sid, 0), got[1].Objects[0].Key)
	assert.NotNil(t, ofA.Find(got[2].Objects[0].Key, got[2].Objects[0].Version))

	own.exec(t, "DELETE FROM recording WHERE session_id = $1", own.sid)
	require.NoError(t, run(own), "a deleted recording needs no lock")
}

// TestWaitingLocksLogOnce: recordings whose bucket is away wait one by one, and the log
// has one line for each organization, not for each recording.
func TestWaitingLocksLogOnce(t *testing.T) {
	a, b, p, _, _ := twoBuckets(t)
	warned := warnLines(t)
	locks := session.NewLocks()
	locks.Add(&fakeHook{until: time.Now().Add(time.Hour)}, on)
	run := session.RecordingLockWork(a.pool, p, locks)
	waiting := []recEnv{a.old(t, p, bucketA, 1, "1 day"), a.old(t, p, bucketA, 1, "1 day"), a.old(t, p, bucketA, 1, "1 day"), b.old(t, p, bucketB, 1, "1 day")}
	delete(p.own, a.f.OrgID)
	delete(p.own, b.f.OrgID)
	for _, e := range waiting {
		_, waits := errors.AsType[*river.JobSnoozeError](run(t.Context(), e.f.OrgID, e.sid))
		require.True(t, waits)
	}
	lines := warned()
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], a.f.OrgID.String())
	assert.Contains(t, lines[1], b.f.OrgID.String())
}
