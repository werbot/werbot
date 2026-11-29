package oauth

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// GCClientMetadata deletes cached client metadata that expired over a day
// ago and returns how many rows went.
func GCClientMetadata(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var n int64
	err := dbx.System(ctx, pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
		var err error
		n, err = dbq.New(tx).GCClientMetadata(ctx)
		return err
	})
	return n, err
}

// ClientMetadataGCArgs is the oauth_client_metadata.gc job.
type ClientMetadataGCArgs struct{}

// Kind implements river.JobArgs.
func (ClientMetadataGCArgs) Kind() string { return "oauth_client_metadata.gc" }

// InsertOpts runs the job in the maintenance queue.
func (ClientMetadataGCArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

type clientMetadataGCWorker struct {
	river.WorkerDefaults[ClientMetadataGCArgs]
	pool *pgxpool.Pool
}

func (w *clientMetadataGCWorker) Work(ctx context.Context, _ *river.Job[ClientMetadataGCArgs]) error {
	_, err := GCClientMetadata(ctx, w.pool)
	return err
}

// RegisterJobs adds the oauth_client_metadata.gc worker and returns its
// periodic job (daily, run by the River leader) for jobs.NewClient.
func RegisterJobs(workers *river.Workers, pool *pgxpool.Pool) []*river.PeriodicJob {
	river.AddWorker(workers, &clientMetadataGCWorker{pool: pool})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(river.PeriodicInterval(24*time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return ClientMetadataGCArgs{}, nil },
			&river.PeriodicJobOpts{ID: "oauth_client_metadata.gc"}),
	}
}
