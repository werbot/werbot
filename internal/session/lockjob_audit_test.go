package session_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// refusal is an error of the recordings bucket: a code, and a text that names
// what nobody but the operator may read.
type refusal struct{}

func (refusal) Error() string     { return "PUT https://bucket.example.com/pre/key: AccessDenied" }
func (refusal) ErrorCode() string { return "AccessDenied" }

// lockEvents are the audit events of the lock job of the recording of e.
func (e recEnv) lockEvents(t *testing.T) (events []string) {
	t.Helper()
	rows, err := e.sys.Query(t.Context(), `SELECT action || ' ' || actor_kind || ' ' || target_type || ' ' || data::text
		FROM audit_event WHERE org_id = $1 AND target_id = $2 AND action LIKE 'recording.lock%' ORDER BY id`, e.f.OrgID, e.sid.String())
	require.NoError(t, err)
	events, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return events
}

// TestLockJobFailureIsAudited: the owner of an organization reads in the audit log
// that a recording is not locked: once at the 5th attempt and once when the last
// one failed. The event names the recording and the code of the bucket, nothing
// else of the error. A job that waits for its bucket, one that succeeds and
// another organization write none.
func TestLockJobFailureIsAudited(t *testing.T) {
	a, b, p, _, _ := twoBuckets(t)
	hook, locks := &fakeHook{until: time.Now().Add(time.Hour)}, session.NewLocks()
	locks.Add(hook, on)
	own, inB := a.old(t, p, bucketA, 1, "1 day"), b.old(t, p, bucketB, 1, "1 day")
	run := func(e recEnv, attempt int) error {
		return session.WorkRecordingLockAttempt(t.Context(), a.pool, p, locks, e.f.OrgID, e.sid, attempt)
	}
	const delayed, givenUp = "recording.lock_delayed", "recording.lock_given_up"
	event := func(action, code string) string {
		data, err := json.Marshal(map[string]string{"code": code})
		require.NoError(t, err)
		return fmt.Sprintf(`%s system session {"code": %s}`, action, data[len(`{"code":`):len(data)-1])
	}

	require.NoError(t, run(own, 5), "control")
	hook.err = fmt.Errorf("worm: %w", refusal{})
	for attempt := 1; attempt <= 25; attempt++ {
		require.ErrorIs(t, run(own, attempt), refusal{}, "the job still fails")
		want := []string{}
		if attempt >= 5 {
			want = append(want, event(delayed, "AccessDenied"))
		}
		if attempt == 25 {
			want = append(want, event(givenUp, "AccessDenied"))
		}
		require.Equal(t, want, own.lockEvents(t), "attempt %d", attempt)
	}

	for word, err := range map[string]error{"timeout": context.DeadlineExceeded, "failed": errors.New("secret text")} {
		other := a.old(t, p, bucketA, 1, "1 day")
		hook.err = err
		require.Error(t, run(other, 5))
		assert.Equal(t, []string{event(delayed, word)}, other.lockEvents(t))
	}

	waits := a.old(t, p, bucketA, 1, "1 day")
	delete(p.own, a.f.OrgID)
	require.Error(t, run(waits, 5), "control: it waits")
	assert.Empty(t, waits.lockEvents(t))
	hook.err = nil
	require.NoError(t, run(inB, 25))
	var ofB int
	require.NoError(t, b.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event WHERE org_id = $1", b.f.OrgID).Scan(&ofB))
	assert.Zero(t, ofB, "nothing of A is written for B")
}

// endHook is at work when the context of the job ends; it answers err, or that of
// the context.
type endHook struct {
	fakeHook
	stop func()
	err  error
}

func (h *endHook) OnFinish(ctx context.Context, _ recordings.Recording) (time.Time, error) {
	h.stop()
	<-ctx.Done()
	return time.Time{}, cmp.Or(h.err, ctx.Err())
}

// TestLockJobAuditedAtItsEnd: the event is written although the time of the job is
// over. It is not when the server stops: River gives that attempt back, so the job
// is not at its end. A refusal that came before the stop counts, and is told.
func TestLockJobAuditedAtItsEnd(t *testing.T) {
	a, _, p, _, _ := twoBuckets(t)
	for name, c := range map[string]struct {
		stops  bool
		err    error
		events int
	}{
		"time limit":                 {events: 1},
		"server stops":               {stops: true},
		"refused, then server stops": {stops: true, err: refusal{}, events: 1},
	} {
		for _, attempt := range []int{5, 25} {
			ctx, stop := context.WithCancel(t.Context())
			hook := &endHook{stop: stop, err: c.err}
			if !c.stops {
				ctx, stop = context.WithTimeout(t.Context(), 500*time.Millisecond)
				hook.stop = func() {}
			}
			locks := session.NewLocks()
			locks.Add(hook, on)
			own := a.old(t, p, bucketA, 1, "1 day")
			require.Error(t, session.WorkRecordingLockAttempt(ctx, a.pool, p, locks, own.f.OrgID, own.sid, attempt))
			stop()
			assert.Len(t, own.lockEvents(t), c.events, "%s, attempt %d", name, attempt)
		}
	}
}

// TestRecordingJobsStillWorkedInMaintenance: the jobs that an older server queued in
// maintenance are worked, and a lock job there holds back a second one for the same
// recording.
func TestRecordingJobsStillWorkedInMaintenance(t *testing.T) {
	e := newLockEnv(t)
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	e.locks.Add(&fakeHook{until: until}, on)
	e.finished(t)
	require.Len(t, e.lockJobs(t), 1, "control: a queue of its own")
	e.exec(t, "UPDATE river_job SET queue = $1 WHERE kind = 'recording.lock'", jobs.QueueMaintenance)
	res, err := e.client.Insert(t.Context(), session.RecordingLockArgs{OrgID: e.f.OrgID, SessionID: e.sid}, nil)
	require.NoError(t, err)
	assert.True(t, res.UniqueSkippedAsDuplicate)
	old, err := e.client.Insert(t.Context(), session.RecordingRetentionArgs{}, &river.InsertOpts{Queue: jobs.QueueMaintenance})
	require.NoError(t, err)
	e.runLockJob(t, "completed")
	require.Eventually(t, func() bool {
		job, err := e.client.JobGet(t.Context(), old.Job.ID)
		return err == nil && job.State == rivertype.JobStateCompleted
	}, 15*time.Second, 20*time.Millisecond)
	require.NotNil(t, e.retainUntil(t))
	assert.True(t, until.Equal(*e.retainUntil(t)))
}
