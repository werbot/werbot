package usage

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/usage/dbq"
)

// PruneArgs is the daily usage.prune job.
type PruneArgs struct{}

// Kind implements river.JobArgs.
func (PruneArgs) Kind() string { return "usage.prune" }

// InsertOpts runs the job in the maintenance queue.
func (PruneArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

type pruneWorker struct {
	river.WorkerDefaults[PruneArgs]
	pool *pgxpool.Pool
}

func (w *pruneWorker) Work(ctx context.Context, _ *river.Job[PruneArgs]) error {
	return prune(ctx, w.pool, time.Now())
}

// prune deletes the rows of every organization whose day is more than
// Retention before the UTC day of now. The rows are day marks and no audit
// evidence: legal holds do not cover them.
func prune(ctx context.Context, pool *pgxpool.Pool, now time.Time) error {
	return dbx.System(ctx, pool, dbx.ReasonUsage, func(tx pgx.Tx) error {
		return dbq.New(tx).Prune(ctx, date(now.Add(-Retention)))
	})
}

var pruneSchedule = river.PeriodicInterval(24 * time.Hour)

// RegisterJobs adds the usage.prune worker and returns its daily periodic
// job, run on start too, for jobs.NewClient.
func RegisterJobs(workers *river.Workers, pool *pgxpool.Pool) []*river.PeriodicJob {
	river.AddWorker(workers, &pruneWorker{pool: pool})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(pruneSchedule, func() (river.JobArgs, *river.InsertOpts) { return PruneArgs{}, nil },
			&river.PeriodicJobOpts{ID: "usage.prune", RunOnStart: true}),
	}
}
