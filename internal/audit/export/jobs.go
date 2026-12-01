package export

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// ExportArgs is the audit.export job of one sink; Org scopes its
// transactions (dbx.InOrg). Args hold ids only, never a secret.
type ExportArgs struct { //nolint:revive // name fixed by contract K3 §3.8 (T10, T11 use it)
	Org    uuid.UUID `json:"org_id"`
	SinkID uuid.UUID `json:"sink_id"`
}

// Kind implements river.JobArgs.
func (ExportArgs) Kind() string { return "audit.export" }

// exportUniqueStates leave out completed, discarded and cancelled: the
// schedule enqueues a sink again once its last job finished.
var exportUniqueStates = []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending,
	rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled}

// InsertOpts keeps one live job per sink, retried without end in the export queue.
func (ExportArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueExport, MaxAttempts: math.MaxInt16,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: exportUniqueStates}}
}

// ScheduleArgs is the audit.export.schedule job: it enqueues every enabled
// sink, alerts on failing ones and sets the lag metric.
type ScheduleArgs struct{}

// Kind implements river.JobArgs.
func (ScheduleArgs) Kind() string { return "audit.export.schedule" }

// InsertOpts runs the job in the export queue.
func (ScheduleArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueExport} }

// Backoff is the wait before retry attempt: 5 s doubling up to 1 h.
func Backoff(attempt int) time.Duration {
	return min(time.Hour, 5*time.Second<<min(max(attempt-1, 0), 10))
}

// minSnooze keeps a Retry-After of 0 or 1 s from re-running the job at once.
const minSnooze = 5 * time.Second

// snoozeOn turns a Retry-After answer into a snooze of 5 s to 1 h; a snooze
// is not an attempt.
func snoozeOn(err error) error {
	if ra, ok := errors.AsType[*RetryAfterError](err); ok {
		return river.JobSnooze(min(max(ra.After, minSnooze), time.Hour))
	}
	return err
}

type exportWorker struct {
	river.WorkerDefaults[ExportArgs]
	deps Deps
}

func (w *exportWorker) Work(ctx context.Context, job *river.Job[ExportArgs]) error {
	return snoozeOn(Run(ctx, w.deps, job.Args.Org, job.Args.SinkID))
}

// NextRetry is Backoff of the attempt.
func (w *exportWorker) NextRetry(job *river.Job[ExportArgs]) time.Time {
	return time.Now().Add(Backoff(job.Attempt))
}

// Timeout covers RunBudget (60 s) plus one delivery (15 s).
func (w *exportWorker) Timeout(*river.Job[ExportArgs]) time.Duration { return 2 * time.Minute }

type scheduleWorker struct {
	river.WorkerDefaults[ScheduleArgs]
	deps Deps
}

func (w *scheduleWorker) Work(ctx context.Context, _ *river.Job[ScheduleArgs]) error {
	return schedule(ctx, w.deps, river.ClientFromContext[pgx.Tx](ctx))
}

// schedule enqueues an export job for every enabled sink, sets its lag
// gauge and alerts on sinks failing for over an hour, in one system
// transaction over every organization.
func schedule(ctx context.Context, d Deps, client *river.Client[pgx.Tx]) error {
	return dbx.System(ctx, d.Pool, dbx.ReasonFanout, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		sinks, err := q.ListEnabledSinks(ctx)
		if err != nil {
			return err
		}
		params := make([]river.InsertManyParams, len(sinks))
		for i, s := range sinks {
			params[i] = river.InsertManyParams{Args: ExportArgs{Org: s.OrgID, SinkID: s.ID}}
			d.Metrics.Gauge("werbot_audit_sink_lag_seconds", "Seconds since the audit sink last completed a delivery run.",
				"sink", s.ID.String()).Set(s.LagSeconds)
		}
		if len(params) > 0 {
			if _, err := client.InsertManyTx(ctx, tx, params); err != nil {
				return err
			}
		}
		return alertFailing(ctx, d, tx, q)
	})
}

// RegisterJobs adds the audit.export and audit.export.schedule workers and
// returns the schedule's periodic job (every 5 s, also at start) for
// jobs.NewClient.
func RegisterJobs(workers *river.Workers, deps Deps) []*river.PeriodicJob {
	river.AddWorker(workers, &exportWorker{deps: deps})
	river.AddWorker(workers, &scheduleWorker{deps: deps})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(river.PeriodicInterval(5*time.Second),
			func() (river.JobArgs, *river.InsertOpts) { return ScheduleArgs{}, nil },
			&river.PeriodicJobOpts{ID: "audit.export.schedule", RunOnStart: true}),
	}
}
