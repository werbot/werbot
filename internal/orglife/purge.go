package orglife

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/jobs"
)

const (
	// PurgeEvery is how often the server looks for what has to go.
	PurgeEvery = time.Hour
	// purgeTimeout bounds one job, below jobs.RescueStuckJobsAfter: a live one
	// never runs twice. The next hour does what is left.
	purgeTimeout = 9 * time.Minute
)

// PurgeArgs is the orglife.purge job, which looks at all organizations.
type PurgeArgs struct{}

// Kind implements river.JobArgs.
func (PurgeArgs) Kind() string { return "orglife.purge" }

// InsertOpts keeps one live job in the maintenance queue. It has one attempt: the
// job of the next hour is the next one.
func (PurgeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByState: liveStates}}
}

type purgeWorker struct {
	river.WorkerDefaults[PurgeArgs]
	exports *oldExports
}

// RegisterPurge adds the workers of orglife.purge and orglife.purge_own and
// returns the periodic job.
func RegisterPurge(workers *river.Workers, pool *pgxpool.Pool, stores *Stores, logger *slog.Logger) []*river.PeriodicJob {
	exports := &oldExports{pool: pool, stores: stores, logger: logger}
	river.AddWorker(workers, &purgeWorker{exports: exports})
	river.AddWorker(workers, &purgeOwnWorker{exports: exports})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(river.PeriodicInterval(PurgeEvery),
			func() (river.JobArgs, *river.InsertOpts) { return PurgeArgs{}, nil },
			&river.PeriodicJobOpts{ID: "orglife.purge"}),
	}
}

// Timeout implements river.Worker.
func (*purgeWorker) Timeout(*river.Job[PurgeArgs]) time.Duration { return purgeTimeout }

// Work purges old exports.
func (w *purgeWorker) Work(ctx context.Context, _ *river.Job[PurgeArgs]) error {
	return w.exports.purge(ctx)
}
