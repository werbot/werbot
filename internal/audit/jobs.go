package audit

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// PartitionsArgs is the audit.partitions job (EnsurePartitions).
type PartitionsArgs struct{}

// Kind implements river.JobArgs.
func (PartitionsArgs) Kind() string { return "audit.partitions" }

// InsertOpts runs the job in the maintenance queue.
func (PartitionsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

// RetentionArgs is the audit.retention job (OrgRetention.Run, Retention.Run).
type RetentionArgs struct{}

// Kind implements river.JobArgs.
func (RetentionArgs) Kind() string { return "audit.retention" }

// InsertOpts runs the job in the maintenance queue.
func (RetentionArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

var dailySchedule = river.PeriodicInterval(24 * time.Hour)

type partitionsWorker struct {
	river.WorkerDefaults[PartitionsArgs]
	pool *pgxpool.Pool
}

func (w *partitionsWorker) Work(ctx context.Context, _ *river.Job[PartitionsArgs]) error {
	return EnsurePartitions(ctx, w.pool)
}

type retentionWorker struct {
	river.WorkerDefaults[RetentionArgs]
	r    *Retention
	orgs *OrgRetention
}

// orgRetentionBudget is how much of the run the organizations get; the rest is
// for the month tables.
const orgRetentionBudget = 6 * time.Minute

// Work runs the retention of the organizations, then that of the installation,
// whether or not the first one got done.
func (w *retentionWorker) Work(ctx context.Context, _ *river.Job[RetentionArgs]) error {
	now := time.Now()
	orgCtx, cancel := context.WithTimeout(ctx, orgRetentionBudget)
	err := w.orgs.Run(orgCtx, now)
	cancel()
	return errors.Join(err, w.r.Run(ctx, now))
}

// Timeout covers several DETACH … CONCURRENTLY waits (each up to the pool's
// 30 s statement timeout) and lock retries; it stays below
// jobs.RescueStuckJobsAfter. An interrupted run is finished by River's retry
// or the next daily run (Ruling G6).
func (w *retentionWorker) Timeout(*river.Job[RetentionArgs]) time.Duration { return 9 * time.Minute }

// RegisterJobs adds the audit.partitions and audit.retention workers and
// returns their daily periodic jobs for jobs.NewClient; audit.partitions also
// runs at start. retention is config.AuditRetention (0 keeps everything) and
// keep the plans of the organizations, which can keep less (nil: none); holds
// are the legal holds that keep events (nil: none); reg counts the months kept.
func RegisterJobs(workers *river.Workers, pool *pgxpool.Pool, retention time.Duration, keep PlanKeep, holds *Holds, reg *metrics.Registry, logger *slog.Logger) []*river.PeriodicJob {
	river.AddWorker(workers, &partitionsWorker{pool: pool})
	river.AddWorker(workers, &retentionWorker{r: NewRetention(pool, retention, holds, reg, logger), orgs: NewOrgRetention(pool, retention, keep, holds, logger)})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(dailySchedule,
			func() (river.JobArgs, *river.InsertOpts) { return PartitionsArgs{}, nil },
			&river.PeriodicJobOpts{ID: "audit.partitions", RunOnStart: true}),
		river.NewPeriodicJob(dailySchedule,
			func() (river.JobArgs, *river.InsertOpts) { return RetentionArgs{}, nil },
			&river.PeriodicJobOpts{ID: "audit.retention"}),
	}
}
