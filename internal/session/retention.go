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
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk/recordings"
)

// expiredPage is the page size of RetentionCandidates.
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
	pool    *pgxpool.Pool
	store   RecordingStore
	locks   *Locks
	metrics *metrics.Registry
}

func (w *recordingRetentionWorker) Work(ctx context.Context, _ *river.Job[RecordingRetentionArgs]) error {
	_, err := ApplyRecordingRetention(ctx, w.pool, w.store, w.locks, time.Now(), w.metrics)
	return err
}

// ApplyRecordingRetention deletes the recordings due at now and returns how
// many: retain_until passed, or no retain_until and the organization's
// recording_retention elapsed (NULL keeps them). It walks every candidate
// page by page (Ruling T9-d): the exact object versions go first, then the
// page's rows with one recording.retention event per organization in a short
// transaction, so a canceled pass keeps the pages it finished. A recording any
// lock hook holds, or whose hold cannot be read, is skipped (held, failed)
// without failing the pass. A store error keeps that recording's row, the
// walk goes on and the pass fails at the end, so the job is retried (Ruling
// C17). reg, when not nil, counts the skipped recordings by reason.
func ApplyRecordingRetention(ctx context.Context, pool *pgxpool.Pool, store RecordingStore, locks *Locks, now time.Time, reg *metrics.Registry) (int, error) {
	p := &retentionPass{pool: pool, store: store, locks: locks, reg: reg}
	if err := p.loadCutoffs(ctx); err != nil {
		return 0, fmt.Errorf("recording retention: %w", err)
	}
	cursor := dbq.RetentionCandidatesParams{Now: now, Lim: expiredPage}
	total := 0
	var errs error
	for {
		var rows []dbq.RetentionCandidatesRow
		if err := dbx.System(ctx, pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
			rows, err = dbq.New(tx).RetentionCandidates(ctx, cursor)
			return err
		}); err != nil {
			return total, errors.Join(errs, fmt.Errorf("recording retention: %w", err))
		}
		n, err := p.page(ctx, rows)
		total, errs = total+n, errors.Join(errs, err)
		if len(rows) < expiredPage || ctx.Err() != nil {
			return total, errs
		}
		last := rows[len(rows)-1]
		cursor.AfterEnded, cursor.AfterSession = last.EndedAt, last.SessionID
	}
}

// retentionPass is one run of ApplyRecordingRetention.
type retentionPass struct {
	pool    *pgxpool.Pool
	store   RecordingStore
	locks   *Locks
	reg     *metrics.Registry
	cutoffs map[uuid.UUID]time.Time // recording_retention cutoff by organization
}

// tally is the outcome of one organization in one page.
type tally struct {
	ids          []uuid.UUID // objects deleted, rows to delete
	held, failed int
}

func (p *retentionPass) loadCutoffs(ctx context.Context) error {
	var orgs []dbq.RecordingRetentionOrgsRow
	if err := dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		orgs, err = dbq.New(tx).RecordingRetentionOrgs(ctx)
		return err
	}); err != nil {
		return err
	}
	p.cutoffs = make(map[uuid.UUID]time.Time, len(orgs))
	for _, o := range orgs {
		p.cutoffs[o.OrgID] = o.Before
	}
	return nil
}

// page expires the recordings of one page and commits their rows by
// organization. The rows whose objects are gone are committed even when a
// store call of the page failed.
func (p *retentionPass) page(ctx context.Context, rows []dbq.RetentionCandidatesRow) (int, error) {
	tallies := map[uuid.UUID]*tally{}
	var errs error
	for _, row := range rows {
		t := tallies[row.OrgID]
		if t == nil {
			t = &tally{}
			tallies[row.OrgID] = t
		}
		errs = errors.Join(errs, p.expire(ctx, dbq.FindRecordingsRow(row), t))
	}
	total := 0
	for org, t := range tallies {
		n, err := p.commit(ctx, org, t)
		total, errs = total+n, errors.Join(errs, err)
	}
	return total, errs
}

// expire deletes the objects of one recording unless a hook holds it: its
// chunks and manifest at their versions and, by key, chunk number chunks,
// which an ingest whose transaction rolled back after its Put may have left.
func (p *retentionPass) expire(ctx context.Context, row dbq.FindRecordingsRow, t *tally) error {
	r, err := toRecording(row)
	if err != nil {
		p.skip("failed", &t.failed)
		return fmt.Errorf("recording %s: %w", row.SessionID, err)
	}
	switch held, err := p.locks.Held(ctx, r); {
	case err != nil:
		p.skip("failed", &t.failed) // kept; the hold is asked again next pass
		return nil
	case held:
		p.skip("held", &t.held)
		return nil
	}
	r.Objects = append(r.Objects, recordings.Object{Key: ChunkKey(r.OrgID, r.SessionID, int(row.Chunks))})
	if err := p.store.Delete(ctx, r.OrgID, r.SessionID, r.Objects); err != nil {
		p.skip("failed", &t.failed)
		return fmt.Errorf("recording %s: %w", r.SessionID, err)
	}
	t.ids = append(t.ids, r.SessionID)
	return nil
}

// skip counts a skipped recording in n and in the metric.
func (p *retentionPass) skip(reason string, n *int) {
	*n++
	if p.reg != nil {
		p.reg.Counter("werbot_recording_retention_skipped_total",
			"Recordings recording.retention kept although due: held by a lock hook or failed.", "reason", reason).Inc()
	}
}

// commit deletes the recording rows of t with one recording.retention event
// of the organization.
func (p *retentionPass) commit(ctx context.Context, org uuid.UUID, t *tally) (int, error) {
	var n int64
	var before any // nil: the organization keeps recordings forever, only rules expire them
	if b, ok := p.cutoffs[org]; ok {
		before = b
	}
	err := dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		if n, err = dbq.New(tx).DeleteRecordings(ctx, dbq.DeleteRecordingsParams{OrgID: org, SessionIds: t.ids}); err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &org, ActorKind: "system", Action: "recording.retention",
			Data: map[string]any{"count": n, "before": before, "held": t.held, "failed": t.failed}})
	})
	if err != nil {
		return 0, err
	}
	return int(n), nil
}
