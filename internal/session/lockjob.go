package session

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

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
	pool  *pgxpool.Pool
	locks *Locks
}

// Work asks the enforced hooks to lock the recording and keeps it at least
// until the latest time they return. A hook error fails the job, which River
// retries.
func (w *recordingLockWorker) Work(ctx context.Context, job *river.Job[RecordingLockArgs]) error {
	a := job.Args
	found, err := findRecordings(ctx, w.pool, a.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{a.SessionID}})
	if err != nil || len(found) == 0 {
		return err // a deleted recording needs no lock
	}
	until, err := w.locks.OnFinish(ctx, found[0])
	if err != nil || until.IsZero() {
		return err
	}
	return dbx.InOrg(ctx, w.pool, a.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return dbq.New(tx).SetRecordingRetainUntil(ctx, dbq.SetRecordingRetainUntilParams{
			RetainUntil: until, SessionID: a.SessionID, OrgID: a.OrgID})
	})
}
