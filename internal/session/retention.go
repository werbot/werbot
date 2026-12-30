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

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session/dbq"
)

// expiredPage is the page size of RetentionCandidates.
const expiredPage = 100

var recordingRetentionSchedule = river.PeriodicInterval(24 * time.Hour)

// RecordingRetentionArgs is the recording.retention job.
type RecordingRetentionArgs struct{}

// Kind implements river.JobArgs.
func (RecordingRetentionArgs) Kind() string { return "recording.retention" }

// InsertOpts runs the job in the queue of recordings.
func (RecordingRetentionArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueRecordings}
}

// recordingTurnLimit is how long an organization works on a page before the
// others get their turn. Without it a store or a hook that does not answer
// would use up the job for whom it answers too.
const recordingTurnLimit = 20 * time.Second

// recordingRetentionTimeout is the time of a pass. River's default, a minute,
// is too short when several own buckets do not answer.
const recordingRetentionTimeout = 9 * time.Minute

type recordingRetentionWorker struct {
	river.WorkerDefaults[RecordingRetentionArgs]
	chunkAccess
	pool    *pgxpool.Pool
	locks   *Locks
	keep    PlanKeep
	metrics *metrics.Registry
}

// Timeout implements river.Worker; it stays below jobs.RescueStuckJobsAfter.
func (*recordingRetentionWorker) Timeout(*river.Job[RecordingRetentionArgs]) time.Duration {
	return recordingRetentionTimeout
}

func (w *recordingRetentionWorker) Work(ctx context.Context, _ *river.Job[RecordingRetentionArgs]) error {
	_, err := ApplyRecordingRetention(ctx, w.pool, w.stores, w.keys, w.locks, w.keep, time.Now(), w.metrics)
	return err
}

// ApplyRecordingRetention deletes the recordings due at now and returns how
// many: retain_until passed, or no retain_until and the shorter of the
// organization's recording_retention and its plan elapsed (neither set keeps
// them; a nil keep has no plans). The organizations take turns of one page
// (Ruling T9-d): the exact object versions go first, each from the store its
// recording lies in, then the page's rows with one recording.retention event in
// a short transaction, so a canceled pass keeps the pages it finished. A
// recording any lock hook holds, or whose hold cannot be read, is skipped
// (held, failed) without failing the pass. When there is no hook and nobody can say
// whether a former module left holds (ErrLeftHolds), the organization keeps
// everything and the pass fails. A store
// error keeps that recording's row, the walk goes on and the pass fails at the
// end, so the job is retried (Ruling C17); so it does when the plan of an
// organization is not known, and nothing goes that only the plan would delete
// (Ruling T9b-b). The recordings of a store or a data key that cannot be used,
// a removed own bucket or a lost key, stay as they are and take no place in the
// pages, with one warning for the organization (Ruling G14). A recording waits
// for its recording.lock job (dueRecordings), and one that got a chunk or its
// manifest meanwhile stays for the next pass. A recording is marked before its first object
// goes (begin): from then on it takes no chunk, and no hold that is set counts it. What a
// pass that was cut off leaves has the mark, and the next one asks again: it goes on, or
// keeps the rest (keepRest). reg, when not nil,
// counts the skipped recordings by reason.
func ApplyRecordingRetention(ctx context.Context, pool *pgxpool.Pool, stores Stores, keys *orgkey.Keys, locks *Locks, keep PlanKeep, now time.Time, reg *metrics.Registry) (int, error) {
	p := &retentionPass{chunkAccess: chunkAccess{stores, keys}, pool: pool, locks: locks, keep: keep, now: now, reg: reg, limit: recordingTurnLimit}
	return p.run(ctx)
}

// retentionPass is one run of ApplyRecordingRetention.
type retentionPass struct {
	chunkAccess
	pool  *pgxpool.Pool
	locks *Locks
	keep  PlanKeep
	now   time.Time
	reg   *metrics.Registry
	limit time.Duration // recordingTurnLimit
}

// tally is the outcome of one page.
type tally struct {
	gone         []uuid.UUID // objects deleted, rows to delete
	held, failed int
	looked       time.Duration // what keepRest took
	own          ownResult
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
		queue[i] = &orgRecordings{id: id, leftOut: []string{}}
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
// has another page and is not stuck: a store or a data key was left out just now,
// for one. A plan that is not known only leaves out its term, for it can but
// shorten the one of the organization (Ruling T9b-b).
func (p *retentionPass) turn(ctx context.Context, o *orgRecordings) (n int, more bool, err error) {
	turnCtx, cancel := context.WithTimeout(ctx, p.limit)
	defer cancel()
	term, planErr := p.term(turnCtx, o)
	rows, before, err := p.due(turnCtx, o, term.keep)
	if err != nil || len(rows) == 0 {
		return 0, false, errors.Join(planErr, err)
	}
	t, leftBefore := &tally{}, len(o.leftOut)
	done, errs := p.page(turnCtx, o, rows, term, t)
	if done == 0 {
		return 0, errors.Is(errs, errPlanChanged), errors.Join(planErr, errs, turnCtx.Err())
	}
	cut := turnCtx.Err() != nil
	o.giveUp(ctx, t.own, cut)
	n, err = p.commit(ctx, o.id, before, t)
	left := len(o.leftOut) > leftBefore
	more = err == nil && (left || cut && n > 0 || !cut && (done < len(rows) || len(rows) == expiredPage))
	return n, more, errors.Join(planErr, errs, err)
}

// page expires rows until ctx ends, the plan of term is out of date, the holds of a
// former module cannot be read, a store or data key was left out or the own bucket is
// down, and returns how many it got done with. The row of a changed plan or of such
// holds is not among them.
func (p *retentionPass) page(ctx context.Context, o *orgRecordings, rows []dueRecording, term planTerm, t *tally) (done int, errs error) {
	left := len(o.leftOut)
	for _, row := range rows {
		if ctx.Err() != nil || t.own.down() {
			break
		}
		err := p.expire(ctx, o, row, term, t)
		if errors.Is(err, errPlanChanged) {
			if done == 0 { // the plan changed at once: go on without it
				o.unplanned, errs = true, err
			}
			break // the next turn asks for the new plan
		}
		if errors.Is(err, errTurnOver) {
			break // undecided: the next turn begins with this row
		}
		errs = errors.Join(errs, err)
		if errors.Is(err, ErrLeftHolds) {
			break // the answer for the next one would be the same
		}
		done++
		if len(o.leftOut) > left {
			break // the cursor stays before row, so that due counts it
		}
		o.afterEnded, o.afterSession = row.SessionEnded, row.SessionID
	}
	return done, errs
}

// expire deletes the objects of one recording from its store, unless that or
// its data key cannot be used (left out of o) or it has to stay (begin): its chunks and
// manifest at their versions, then what a rolled back upload may have left.
// errPlanChanged: the term is out of date, nothing was deleted; errTurnOver: ctx ended
// before it was decided. A failure of an own bucket is no error: it concerns one
// organization, and the next pass tries again.
func (p *retentionPass) expire(ctx context.Context, o *orgRecordings, row dueRecording, term planTerm, t *tally) error {
	store, err := p.open(ctx, o, row.FindRecordingsRow)
	if store == nil {
		return err
	}
	r, err := toRecording(row.FindRecordingsRow, store)
	if err != nil {
		p.skip("failed", &t.failed)
		return fmt.Errorf("recording %s: %w", row.SessionID, err)
	}
	if goes, err := p.begin(ctx, o, row, r, term, t); !goes {
		if err != nil && ctx.Err() != nil && !errors.Is(err, errPlanChanged) {
			return errTurnOver
		}
		return err
	}
	err = deleteObjects(ctx, store, row.FindRecordingsRow, r)
	if err == nil {
		t.gone = append(t.gone, row.SessionID)
	} else {
		p.skip("failed", &t.failed)
	}
	if isOwn(row.Store) {
		t.own.add(row.Store, err)
		o.warn(ctx, err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("recording %s: %w", r.SessionID, err)
	}
	return nil
}

// skip counts a skipped recording in n and in the metric.
func (p *retentionPass) skip(reason string, n *int) {
	*n++
	p.skipped(reason, 1)
}

func (p *retentionPass) skipped(reason string, n uint64) {
	if p.reg != nil {
		p.reg.Counter("werbot_recording_retention_skipped_total",
			"Recordings recording.retention kept although due: held by a lock hook, failed, or left out with their store or data key.", "reason", reason).Add(n)
	}
}

// commit deletes the recording rows of t with one recording.retention event
// of the organization. A page that only left something out has none.
func (p *retentionPass) commit(ctx context.Context, org uuid.UUID, before *time.Time, t *tally) (int, error) {
	if len(t.gone)+t.held+t.failed == 0 {
		return 0, nil
	}
	var n int64
	err := dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		if n, err = dbq.New(tx).DeleteRecordings(ctx, dbq.DeleteRecordingsParams{OrgID: org, SessionIds: t.gone}); err != nil {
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
