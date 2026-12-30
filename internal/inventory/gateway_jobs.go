package inventory

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// GC deletes instances whose certificate expired over 24h ago and join tokens
// expired over 7 days ago, across all organizations. The ended sessions of the instances
// go first, in portions: a run that is cut off leaves less for the next one.
func (g *Gateways) GC(ctx context.Context) (instances, tokens int64, err error) {
	for more := true; more; {
		if err := dbx.System(ctx, g.pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
			st := newStore(tx)
			ids, err := st.ExpiredInstances(ctx)
			if err != nil {
				return err
			}
			if more, err = g.clearEnded(ctx, st, ids, nil); err != nil || more {
				return err
			}
			if instances, err = st.DeleteExpiredInstances(ctx); err != nil {
				return err
			}
			tokens, err = st.DeleteExpiredJoinTokens(ctx)
			return err
		}); err != nil {
			return 0, 0, err
		}
	}
	return instances, tokens, nil
}

// clearPortion is how many sessions one transaction clears: about a quarter of a second.
const clearPortion = 20_000

// clearEnded clears a portion of the ended sessions of ids but keep; more: there can be others.
func (g *Gateways) clearEnded(ctx context.Context, st *dbq.Queries, ids, keep []uuid.UUID) (more bool, err error) {
	n, err := st.ClearEndedSessions(ctx, dbq.ClearEndedSessionsParams{InstanceIds: ids, Keep: keep, Portion: g.portion})
	return n == int64(g.portion), err
}

// GCArgs is the hourly gateway.gc job.
type GCArgs struct{}

// Kind implements river.JobArgs.
func (GCArgs) Kind() string { return "gateway.gc" }

// InsertOpts runs the job in the maintenance queue.
func (GCArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueMaintenance} }

var gcSchedule = river.PeriodicInterval(time.Hour)

type gcWorker struct {
	river.WorkerDefaults[GCArgs]
	g *Gateways
}

func (w *gcWorker) Work(ctx context.Context, _ *river.Job[GCArgs]) error {
	_, _, err := w.g.GC(ctx)
	return err
}

// RegisterGatewayJobs adds the gateway.gc worker and returns its hourly
// periodic job for jobs.NewClient.
func RegisterGatewayJobs(workers *river.Workers, g *Gateways) []*river.PeriodicJob {
	river.AddWorker(workers, &gcWorker{g: g})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(gcSchedule,
			func() (river.JobArgs, *river.InsertOpts) { return GCArgs{}, nil },
			&river.PeriodicJobOpts{ID: "gateway.gc"}),
	}
}
