package session_test

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
)

// withJobs is e whose finished recordings queue recording.lock for locks on a
// River client that is not started.
func (e recEnv) withJobs(t *testing.T, p session.Stores, locks *session.Locks) recEnv {
	t.Helper()
	workers, logger := river.NewWorkers(), slog.New(slog.DiscardHandler)
	c, err := jobs.NewClient(e.pool, workers, session.RegisterRecordingJobs(workers, e.pool, p, e.keys, locks, nil, nil, logger), logger)
	require.NoError(t, err)
	e.rec = session.NewRecordings(e.pool, p, e.keys, e.signer, c, locks)
	return e
}

// endedTwoDaysAgo ends the session of e, and finishes a finished recording, two days ago.
func (e recEnv) endedTwoDaysAgo(t *testing.T) {
	t.Helper()
	e.exec(t, "UPDATE session SET ended_at = now() - interval '2 days', end_reason = 'closed' WHERE id = $1", e.sid)
	e.exec(t, "UPDATE recording SET verified_at = now() - interval '2 days' WHERE session_id = $1 AND verified_at IS NOT NULL", e.sid)
}

// dueWithLockJob is a finished recording of e of 3 chunks that is due and whose
// recording.lock job waits.
func (e recEnv) dueWithLockJob(t *testing.T) recEnv {
	t.Helper()
	e.sid = e.f.StartSession(t, e.pool, e.f.MemberID)
	gz, hashes := makeChunks(t, 3)
	e.ingestAll(t, gz, hashes)
	require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
	e.endedTwoDaysAgo(t)
	return e
}

// lockJob puts the recording.lock job of e in state, as River does.
func (e recEnv) lockJob(t *testing.T, state string) {
	t.Helper()
	tag, err := e.sys.Exec(t.Context(), `UPDATE river_job SET state = $1::river_job_state, scheduled_at = now() + interval '1 hour',
		finalized_at = CASE WHEN $1 IN ('completed', 'cancelled', 'discarded') THEN now() END
		WHERE kind = 'recording.lock' AND args->>'session_id' = $2`, state, e.sid.String())
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

// TestRetentionWaitsForLockJob (Ruling T7b-b), an own bucket that was removed
// and comes back: a recording that is due stays until the lock rule was asked,
// and the time of the rule then keeps it.
func TestRetentionWaitsForLockJob(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	hook, locks := &fakeHook{until: time.Now().Add(240 * time.Hour)}, session.NewLocks()
	locks.Add(hook, on)
	a = a.withJobs(t, p, locks).dueWithLockJob(t)
	a.keep1Day(t)
	own := p.own[a.f.OrgID]
	delete(p.own, a.f.OrgID)
	work := func() error { return session.WorkRecordingLock(t.Context(), a.pool, p, locks, a.f.OrgID, a.sid) }
	_, snoozed := errors.AsType[*river.JobSnoozeError](work())
	require.True(t, snoozed)
	a.lockJob(t, "scheduled")
	p.own[a.f.OrgID] = own

	stays := func() {
		t.Helper()
		n, err := a.retain(t, p, locks)
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.True(t, a.hasRecording(t))
		assert.Equal(t, 4, a.objects(ofA))
	}
	stays()
	assert.Empty(t, hook.finishes(), "the rule was not asked yet")
	require.NoError(t, work())
	a.lockJob(t, "completed")
	stays()
	a.exec(t, "UPDATE recording SET retain_until = now() - interval '1 hour' WHERE session_id = $1", a.sid)
	n, err := a.retain(t, p, locks)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the time of the rule is over")
	assert.Zero(t, a.objects(ofA))
}

// TestRetentionLockJobStates (Ruling T7b-b), an ordinary installation whose hook
// fails: a recording stays in every state in which River still runs its job, and
// goes once the job is over, also without a lock. More than a page of such
// recordings hold up nothing. Jobs of another kind or of B, and a job that names
// no recording, hold none.
func TestRetentionLockJobStates(t *testing.T) {
	a, b, p, _, _ := twoBuckets(t)
	delete(p.own, a.f.OrgID)
	delete(p.own, b.f.OrgID)
	hook, locks := &fakeHook{err: errors.New("bucket down")}, session.NewLocks()
	locks.Add(hook, on)
	a = a.withJobs(t, p, locks).dueWithLockJob(t)
	require.Error(t, session.WorkRecordingLock(t.Context(), a.pool, p, locks, a.f.OrgID, a.sid))
	a.oldMany(t, "fs", 120)
	insert := `INSERT INTO river_job (kind, args, max_attempts, queue, state, scheduled_at)
		SELECT 'recording.lock', jsonb_build_object('org_id', $2::text, 'session_id', session_id), 25, 'maintenance', 'retryable', now()
		FROM recording WHERE org_id = $1 AND session_id <> $3`
	a.exec(t, insert, a.f.OrgID, a.f.OrgID.String(), a.sid)
	a.exec(t, `INSERT INTO river_job (kind, args, max_attempts, state) VALUES
		('test.other', '{"org_id": "x", "session_id": "no uuid"}', 1, 'available'),
		('test.other', jsonb_build_object('org_id', $1::text, 'session_id', $2::text), 1, 'available'),
		('recording.lock', jsonb_build_object('org_id', $1::text), 1, 'available'),
		('recording.lock', jsonb_build_object('org_id', $1::text, 'session_id', NULL), 1, 'available')`, a.f.OrgID.String(), a.sid.String())
	a.keep1Day(t)
	for _, state := range []string{"available", "pending", "retryable", "running", "scheduled"} {
		a.lockJob(t, state)
		free := a.old(t, p, "fs", 1, "36 hours")
		n, err := a.retain(t, p, locks)
		require.NoError(t, err)
		assert.Equal(t, 1, n, state)
		assert.True(t, a.hasRecording(t) && !free.hasRecording(t), state)
	}
	a.lockJob(t, "discarded")
	n, err := a.retain(t, p, locks)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the job is over: no lock, and the retention of the organization counts")
	assert.False(t, a.hasRecording(t))
	assert.Equal(t, 120, a.rows(t, "fs"))

	a.exec(t, "UPDATE river_job SET args = args || jsonb_build_object('org_id', $1::text) WHERE kind = 'recording.lock'", b.f.OrgID.String())
	n, err = a.retain(t, p, locks)
	require.NoError(t, err)
	assert.Equal(t, 120, n, "jobs of B")
}
