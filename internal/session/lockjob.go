package session

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/orglife/orgkey"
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

// InsertOpts runs the job in the maintenance queue, once per recording.
func (RecordingLockArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

type recordingLockWorker struct {
	river.WorkerDefaults[RecordingLockArgs]
	chunkAccess
	pool  *pgxpool.Pool
	locks *Locks
}

// lockAgain is when a recording is tried again whose store cannot be used.
const lockAgain = time.Hour

// Work asks the enforced hooks to lock the recording and keeps it at least
// until the latest time they return. A hook error fails the job, which River
// retries. While the own bucket of the recording is removed or cannot be opened,
// no hook is asked and nothing is marked: the job waits, without using up its
// attempts, until the bucket is back or the recording is gone.
func (w *recordingLockWorker) Work(ctx context.Context, job *river.Job[RecordingLockArgs]) error {
	a := job.Args
	found, err := findRecordings(ctx, w.pool, a.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{a.SessionID}})
	if err != nil || len(found) == 0 {
		return err // a deleted recording needs no lock
	}
	store, err := w.storeOf(ctx, a.OrgID, found[0].Store, found[0].EncVersion)
	switch {
	case err != nil && orgkey.Unavailable(err): // the same call may work later
		return err
	case err != nil:
		slog.WarnContext(ctx, "recording lock: the store of the recording cannot be used, it is not locked yet",
			"org_id", a.OrgID, "session_id", a.SessionID, "err", err)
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
