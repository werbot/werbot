package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk/recordings"
)

// expiredPage is the page size of ExpiredRecordings.
const expiredPage = 100

var recordingRetentionSchedule = river.PeriodicInterval(24 * time.Hour)

// RecordingRetentionArgs is the recording.retention job.
type RecordingRetentionArgs struct{}

// Kind implements river.JobArgs.
func (RecordingRetentionArgs) Kind() string { return "recording.retention" }

// InsertOpts runs the job in the maintenance queue.
func (RecordingRetentionArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

type recordingRetentionWorker struct {
	river.WorkerDefaults[RecordingRetentionArgs]
	pool  *pgxpool.Pool
	store RecordingStore
}

func (w *recordingRetentionWorker) Work(ctx context.Context, _ *river.Job[RecordingRetentionArgs]) error {
	_, err := ApplyRecordingRetention(ctx, w.pool, w.store)
	return err
}

// ApplyRecordingRetention deletes the recordings of sessions that ended more
// than their organization's recording_retention ago (NULL keeps them) and
// returns how many. Page by page (Ruling T9-d), the store objects go first,
// then the page's rows with one recording.retention audit event in a short
// transaction, so a canceled pass keeps the pages it finished. A store error
// keeps that recording's row, ends that organization's turn and fails the
// pass, so the job is retried; the other organizations still go.
func ApplyRecordingRetention(ctx context.Context, pool *pgxpool.Pool, store RecordingStore) (int, error) {
	var orgs []dbq.RecordingRetentionOrgsRow
	if err := dbx.System(ctx, pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		orgs, err = dbq.New(tx).RecordingRetentionOrgs(ctx)
		return err
	}); err != nil {
		return 0, fmt.Errorf("recording retention: %w", err)
	}
	total := 0
	var errs error
	for _, o := range orgs {
		for more := true; more; {
			var n int
			var err error
			n, more, err = expirePage(ctx, pool, store, o)
			total += n
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("recording retention: org %s: %w", o.OrgID, err))
				break
			}
		}
	}
	return total, errs
}

// expirePage deletes one page of the organization's expired recordings and
// reports whether the page was full. The rows whose objects are gone are
// committed even when a later store call of the page fails.
func expirePage(ctx context.Context, pool *pgxpool.Pool, store RecordingStore, o dbq.RecordingRetentionOrgsRow) (n int, more bool, err error) {
	var rows []dbq.ExpiredRecordingsRow
	if err = dbx.System(ctx, pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		rows, err = dbq.New(tx).ExpiredRecordings(ctx, dbq.ExpiredRecordingsParams{OrgID: o.OrgID, Before: o.Before, Lim: expiredPage})
		return err
	}); err != nil {
		return 0, false, err
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		if err = store.Delete(ctx, o.OrgID, r.SessionID, chunkObjects(o.OrgID, r.SessionID, int(r.Chunks))); err != nil {
			err = fmt.Errorf("recording %s: %w", r.SessionID, err)
			break
		}
		ids = append(ids, r.SessionID)
	}
	if len(ids) > 0 {
		var txErr error
		n, txErr = deleteRows(ctx, pool, o, ids)
		err = errors.Join(err, txErr)
	}
	return n, len(rows) == expiredPage, err
}

// chunkObjects lists chunks 0 … chunks by key. Chunk number chunks is
// included: an ingest whose transaction rolled back after its Put may have left it.
func chunkObjects(orgID, sessionID uuid.UUID, chunks int) []recordings.Object {
	objects := make([]recordings.Object, chunks+1)
	for seq := range objects {
		objects[seq].Key = ChunkKey(orgID, sessionID, seq)
	}
	return objects
}

// deleteRows deletes the recording rows of ids with one recording.retention event.
func deleteRows(ctx context.Context, pool *pgxpool.Pool, o dbq.RecordingRetentionOrgsRow, ids []uuid.UUID) (int, error) {
	var n int64
	err := dbx.System(ctx, pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		if n, err = dbq.New(tx).DeleteRecordings(ctx, dbq.DeleteRecordingsParams{OrgID: o.OrgID, SessionIds: ids}); err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &o.OrgID, ActorKind: "system", Action: "recording.retention",
			Data: map[string]any{"count": n, "before": o.Before}})
	})
	if err != nil {
		return 0, err
	}
	return int(n), nil
}
