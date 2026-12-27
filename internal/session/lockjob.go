package session

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk/recordings"
)

// RecordingLockArgs is the recording.lock job of a finished recording,
// queued in the FinishRecording transaction while lock hooks exist.
type RecordingLockArgs struct {
	OrgID     uuid.UUID `json:"org_id"`
	SessionID uuid.UUID `json:"session_id"`
}

// Kind is the River job kind.
func (RecordingLockArgs) Kind() string { return "recording.lock" }

// InsertOpts runs the job in the queue of recordings, unless lockQueue says
// otherwise, once per recording.
func (RecordingLockArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueRecordings, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// lockQueue is the queue of recording.lock for a recording in the store kind. A lock
// takes a request for each object, and an own bucket can be slow with each.
func lockQueue(kind string) string {
	if isOwn(kind) {
		return jobs.QueueRecordingsOwn
	}
	return jobs.QueueRecordings
}

type recordingLockWorker struct {
	river.WorkerDefaults[RecordingLockArgs]
	chunkAccess
	pool  *pgxpool.Pool
	locks *Locks
	waits quietLog // of the recordings whose store cannot be used
	own   ownLocks
}

// lockAgain is when a recording is tried again whose store cannot be used.
const lockAgain = time.Hour

// Timeout is long enough for the thousands of objects of a session of a day,
// each of which a hook locks with a request, and below the time after which River
// takes a job for stuck: a live one never runs twice.
func (*recordingLockWorker) Timeout(*river.Job[RecordingLockArgs]) time.Duration {
	return jobs.RescueStuckJobsAfter - time.Minute
}

// Work locks the recording of job. The owner of the organization cannot read the
// server log, so the audit log tells them that it does not work: at the attempt
// lockToldAt, a few minutes after the recording finished, and at the last one. An
// attempt that a stopping server cut off does not count: River gives it back.
func (w *recordingLockWorker) Work(ctx context.Context, job *river.Job[RecordingLockArgs]) error {
	err := w.lock(ctx, job.Args)
	if _, waits := errors.AsType[*river.JobSnoozeError](err); err == nil || waits {
		return err
	}
	switch {
	case errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Canceled):
	case job.Attempt == job.MaxAttempts:
		return errors.Join(err, w.tell(ctx, "recording.lock_given_up", job.Args, err))
	case job.Attempt == lockToldAt:
		return errors.Join(err, w.tell(ctx, "recording.lock_delayed", job.Args, err))
	}
	return err
}

const lockToldAt = 5

// tell writes action on the recording of a into the audit log, with cause as a
// code only: its text can name a bucket or an object. ctx may have ended.
func (w *recordingLockWorker) tell(ctx context.Context, action string, a RecordingLockArgs, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return dbx.InOrg(ctx, w.pool, a.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &a.OrgID, ActorKind: "system", Action: action,
			TargetType: "session", TargetID: a.SessionID.String(), Data: map[string]any{"code": lockCode(cause)}})
	})
}

// lockCode is the code of the bucket in err, or a word when it has none.
func lockCode(err error) string {
	var bucket interface{ ErrorCode() string }
	switch {
	case errors.As(err, &bucket):
		return bucket.ErrorCode()
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "failed"
}

// lockNext is when a lock is tried again whose organization has all its ownLocks.
const lockNext = 5 * time.Second

// lock asks the enforced hooks to lock the recording and keeps it at least
// until the latest time they return. A hook error fails the job, which River
// retries. While the own bucket of the recording is removed or cannot be opened,
// no hook is asked and nothing is marked: the job waits, without using up its
// attempts, until the bucket is back or the recording is gone. So it does while
// ownLocksEach locks in the own bucket of the organization run on this server.
func (w *recordingLockWorker) lock(ctx context.Context, a RecordingLockArgs) error {
	found, err := findRecordings(ctx, w.pool, a.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{a.SessionID}})
	if err != nil || len(found) == 0 {
		return err // a deleted recording needs no lock
	}
	if isOwn(found[0].Store) {
		if !w.own.begin(a.OrgID) {
			return river.JobSnooze(lockNext)
		}
		defer w.own.end(a.OrgID)
	}
	store, err := w.storeOf(ctx, a.OrgID, found[0].Store, found[0].EncVersion)
	switch {
	case err != nil && orgkey.Unavailable(err): // the same call may work later
		return err
	case err != nil:
		w.waits.log(ctx, slog.LevelWarn, a.OrgID, "recording lock: the store of the recording cannot be used, it is not locked yet",
			"session_id", a.SessionID, "err", err)
		return river.JobSnooze(lockAgain)
	}
	r, err := toRecording(found[0], store)
	if err != nil {
		return err
	}
	until, err := w.locks.OnFinish(ctx, r)
	if err != nil || until.IsZero() {
		return err
	}
	return dbx.InOrg(ctx, w.pool, a.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return dbq.New(tx).SetRecordingRetainUntil(ctx, dbq.SetRecordingRetainUntilParams{
			RetainUntil: until, SessionID: a.SessionID, OrgID: a.OrgID})
	})
}
