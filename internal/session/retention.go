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

// recordingTurnLimit is how long an organization works on a page before the
// others get their turn. Without it a store or a hook that does not answer
// would use up the job, a minute, for whom it answers too.
const recordingTurnLimit = 20 * time.Second

type recordingRetentionWorker struct {
	river.WorkerDefaults[RecordingRetentionArgs]
	pool    *pgxpool.Pool
	store   RecordingStore
	locks   *Locks
	keep    PlanKeep
	metrics *metrics.Registry
}

func (w *recordingRetentionWorker) Work(ctx context.Context, _ *river.Job[RecordingRetentionArgs]) error {
	_, err := ApplyRecordingRetention(ctx, w.pool, w.store, w.locks, w.keep, time.Now(), w.metrics)
	return err
}

// ApplyRecordingRetention deletes the recordings due at now and returns how
// many: retain_until passed, or no retain_until and the shorter of the
// organization's recording_retention and its plan elapsed (neither set keeps
// them; a nil keep has no plans). The organizations take turns of one page
// (Ruling T9-d): the exact object versions go first, then the page's rows with
// one recording.retention event in a short transaction, so a canceled pass
// keeps the pages it finished. A recording any lock hook holds, or whose hold
// cannot be read, is skipped (held, failed) without failing the pass. A store
// error keeps that recording's row, the walk goes on and the pass fails at the
// end, so the job is retried (Ruling C17); so it does when the plan of an
// organization is not known, and nothing goes that only the plan would delete
// (Ruling T9b-b). reg, when not nil, counts the skipped recordings by reason.
func ApplyRecordingRetention(ctx context.Context, pool *pgxpool.Pool, store RecordingStore, locks *Locks, keep PlanKeep, now time.Time, reg *metrics.Registry) (int, error) {
	p := &retentionPass{pool: pool, store: store, locks: locks, keep: keep, now: now, reg: reg, limit: recordingTurnLimit}
	return p.run(ctx)
}

// retentionPass is one run of ApplyRecordingRetention.
type retentionPass struct {
	pool  *pgxpool.Pool
	store RecordingStore
	locks *Locks
	keep  PlanKeep
	now   time.Time
	reg   *metrics.Registry
	limit time.Duration // recordingTurnLimit
}

// orgRecordings is the place of the pass in the recordings of an organization.
type orgRecordings struct {
	id           uuid.UUID
	afterEnded   time.Time
	afterSession uuid.UUID
	unplanned    bool // the plan could not be read
}

// tally is the outcome of one page.
type tally struct {
	ids          []uuid.UUID // objects deleted, rows to delete
	held, failed int
}

func (p *retentionPass) run(ctx context.Context) (int, error) {
	var orgs []uuid.UUID
	if err := dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		orgs, err = dbq.New(tx).RecordingRetentionOrgs(ctx)
		return err
	}); err != nil {
		return 0, fmt.Errorf("recording retention: %w", err)
	}
	queue := make([]*orgRecordings, len(orgs))
	for i, id := range orgs {
		queue[i] = &orgRecordings{id: id}
	}
	total := 0
	var errs error
	for len(queue) > 0 {
		if ctx.Err() != nil {
			return total, errors.Join(errs, ctx.Err())
		}
		o := queue[0]
		queue = queue[1:]
		n, more, err := p.turn(ctx, o)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("recording retention: organization %s: %w", o.id, err))
		}
		if total += n; more {
			queue = append(queue, o)
		}
	}
	return total, errs
}

// turn expires the next page of o and commits its rows, also when a store call
// failed, the time of the turn ran out or the plan changed; more means that o
// has another page and is not stuck. A plan that is not known only leaves out
// its term, for it can but shorten the one of the organization (Ruling T9b-b).
func (p *retentionPass) turn(ctx context.Context, o *orgRecordings) (n int, more bool, err error) {
	turnCtx, cancel := context.WithTimeout(ctx, p.limit)
	defer cancel()
	term, planErr := p.term(turnCtx, o)
	rows, before, err := p.due(turnCtx, o, term.keep)
	if err != nil || len(rows) == 0 {
		return 0, false, errors.Join(planErr, err)
	}
	t := &tally{}
	done, errs := p.page(turnCtx, o, rows, term, t)
	if done == 0 {
		return 0, errors.Is(errs, errPlanChanged), errors.Join(planErr, errs, turnCtx.Err())
	}
	n, err = p.commit(ctx, o.id, before, t)
	cut := turnCtx.Err() != nil
	more = err == nil && (cut && n > 0 || !cut && (done < len(rows) || len(rows) == expiredPage))
	return n, more, errors.Join(planErr, errs, err)
}

// page expires rows until ctx ends or the plan of term is out of date, and
// returns how many it got done with. A row it stopped at is not among them.
func (p *retentionPass) page(ctx context.Context, o *orgRecordings, rows []dbq.RetentionCandidatesRow, term planTerm, t *tally) (done int, errs error) {
	for _, row := range rows {
		if ctx.Err() != nil {
			break
		}
		err := p.expire(ctx, dbq.FindRecordingsRow(row), term, t)
		if errors.Is(err, errPlanChanged) {
			if done == 0 { // the plan changed at once: go on without it
				o.unplanned, errs = true, err
			}
			break // the next turn asks for the new plan
		}
		errs = errors.Join(errs, err)
		o.afterEnded, o.afterSession = row.EndedAt, row.SessionID
		done++
	}
	return done, errs
}

// due reads the next page of o: the recordings due by its setting, by planned,
// the term of its plan (0: none), or by a rule. before is the cutoff of the
// first two, nil when the organization keeps recordings for ever.
func (p *retentionPass) due(ctx context.Context, o *orgRecordings, planned time.Duration) (rows []dbq.RetentionCandidatesRow, before *time.Time, err error) {
	err = dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		cutoff, err := q.RecordingRetentionCutoff(ctx, dbq.RecordingRetentionCutoffParams{Now: p.now, OrgID: o.id, KeepSecs: planned.Seconds()})
		if err != nil {
			return err
		}
		if len(cutoff) > 0 {
			before = &cutoff[0]
		}
		rows, err = q.RetentionCandidates(ctx, dbq.RetentionCandidatesParams{OrgID: o.id, Now: p.now, Before: before,
			AfterEnded: o.afterEnded, AfterSession: o.afterSession, Lim: expiredPage})
		return err
	})
	return rows, before, err
}

// expire deletes the objects of one recording unless a hook holds it: its
// chunks and manifest at their versions and, by key, chunk number chunks,
// which an ingest whose transaction rolled back after its Put may have left.
// errPlanChanged: the term is out of date, nothing was deleted.
func (p *retentionPass) expire(ctx context.Context, row dbq.FindRecordingsRow, term planTerm, t *tally) error {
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
	if err := term.check(); err != nil {
		return fmt.Errorf("%w: %w", errPlanChanged, err)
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
func (p *retentionPass) commit(ctx context.Context, org uuid.UUID, before *time.Time, t *tally) (int, error) {
	var n int64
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
