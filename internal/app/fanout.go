package app

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// fanoutPage is how many organizations one fan-out transaction reads.
const fanoutPage int32 = 1000

// VersionFanoutArgs is the daily gateway.version_fanout job: it queues a
// gateway.version_notice job for every organization with an outdated gateway.
// It runs without an organization (tenancy.SystemJobs).
type VersionFanoutArgs struct{}

// Kind implements river.JobArgs.
func (VersionFanoutArgs) Kind() string { return "gateway.version_fanout" }

// InsertOpts runs the job in the maintenance queue.
func (VersionFanoutArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

type versionFanoutWorker struct {
	river.WorkerDefaults[VersionFanoutArgs]
	pool *pgxpool.Pool
}

func (w *versionFanoutWorker) Work(ctx context.Context, _ *river.Job[VersionFanoutArgs]) error {
	return fanOut(ctx, w.pool, river.ClientFromContext[pgx.Tx](ctx), fanoutPage)
}

// Timeout bounds one run (River's default is 1 min) below the rescue time.
func (*versionFanoutWorker) Timeout(*river.Job[VersionFanoutArgs]) time.Duration {
	return jobs.RescueStuckJobsAfter - time.Minute
}

// fanOut queues a version notice job for every organization that has an
// instance the version policy rates below ok, page organizations with a
// recently seen instance at a time, one system transaction per page. An
// organization that has a live job gets no second one. Organizations without
// an outdated gateway get no job: the letter would say nothing.
func fanOut(ctx context.Context, pool *pgxpool.Pool, client *river.Client[pgx.Tx], page int32) error {
	var after uuid.UUID
	for more := true; more; {
		err := dbx.System(ctx, pool, dbx.ReasonFanout, func(tx pgx.Tx) (err error) {
			var orgs []uuid.UUID
			if orgs, after, more, err = inventory.OutdatedOrgs(ctx, tx, after, page); err != nil || len(orgs) == 0 {
				return err
			}
			params := make([]river.InsertManyParams, len(orgs))
			for i, org := range orgs {
				params[i] = river.InsertManyParams{Args: inventory.VersionNoticeArgs{Org: org}}
			}
			_, err = client.InsertManyTx(ctx, tx, params)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// registerVersionFanout adds the gateway.version_fanout worker and returns
// its daily periodic job, run on start too: the letter of an organization is
// remembered in its audit log, so a restart sends nothing twice.
func registerVersionFanout(workers *river.Workers, pool *pgxpool.Pool) []*river.PeriodicJob {
	river.AddWorker(workers, &versionFanoutWorker{pool: pool})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(river.PeriodicInterval(24*time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return VersionFanoutArgs{}, nil },
			&river.PeriodicJobOpts{ID: "gateway.version_fanout", RunOnStart: true}),
	}
}
