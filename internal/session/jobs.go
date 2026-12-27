package session

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// EndLostArgs is the session.end_lost job.
type EndLostArgs struct{}

// Kind implements river.JobArgs.
func (EndLostArgs) Kind() string { return "session.end_lost" }

// InsertOpts runs the job in the maintenance queue, once: the job of the next
// period is its retry, so what stays blocked leaves no retries behind.
func (EndLostArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance, MaxAttempts: 1}
}

// endLostRun is how long one run of the job takes at most: less than
// EndLostInterval, so runs do not pile up.
const endLostRun = 25 * time.Second

var endLostSchedule = river.PeriodicInterval(EndLostInterval)

type endLostWorker struct {
	river.WorkerDefaults[EndLostArgs]
	s       *Service
	started time.Time
}

// Timeout implements river.Worker.
func (*endLostWorker) Timeout(*river.Job[EndLostArgs]) time.Duration { return endLostRun }

func (w *endLostWorker) Work(ctx context.Context, _ *river.Job[EndLostArgs]) error {
	if !w.s.graceOver(w.started) {
		return nil
	}
	_, err := w.s.EndLost(ctx, EndLostAfter)
	return err
}

// StreamTicketGCArgs is the stream_ticket.gc job.
type StreamTicketGCArgs struct{}

// Kind implements river.JobArgs.
func (StreamTicketGCArgs) Kind() string { return "stream_ticket.gc" }

// InsertOpts runs the job in the maintenance queue.
func (StreamTicketGCArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance}
}

type ticketGCWorker struct {
	river.WorkerDefaults[StreamTicketGCArgs]
	s *Service
}

func (w *ticketGCWorker) Work(ctx context.Context, _ *river.Job[StreamTicketGCArgs]) error {
	_, err := w.s.GCStreamTickets(ctx)
	return err
}

// RegisterJobs adds the session.end_lost and stream_ticket.gc workers and
// returns their periodic jobs for jobs.NewClient. started is the process
// start: after a restart the instances need EndLostStartupGrace to heartbeat
// before sessions can be lost. JobsStart gives them that time again.
func RegisterJobs(workers *river.Workers, s *Service, started time.Time) []*river.PeriodicJob {
	river.AddWorker(workers, &endLostWorker{s: s, started: started})
	river.AddWorker(workers, &ticketGCWorker{s: s})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(endLostSchedule,
			func() (river.JobArgs, *river.InsertOpts) { return EndLostArgs{}, nil },
			&river.PeriodicJobOpts{ID: "session.end_lost"}),
		river.NewPeriodicJob(river.PeriodicInterval(StreamTicketGCInterval),
			func() (river.JobArgs, *river.InsertOpts) { return StreamTicketGCArgs{}, nil },
			&river.PeriodicJobOpts{ID: "stream_ticket.gc"}),
	}
}

// RegisterRecordingJobs adds the querylog.ingest, recording.lock and
// recording.retention workers and returns the daily recording.retention
// periodic job for jobs.NewClient. It takes the stores and locks, not
// Recordings: Recordings needs the River client, which needs these workers.
// stores and keys read the chunks of querylog.ingest, and each recording is
// locked in and deleted from the store it lies in.
// keep has the plans of the organizations (nil: none); reg, when not nil, gets
// werbot_recording_retention_skipped_total.
func RegisterRecordingJobs(workers *river.Workers, pool *pgxpool.Pool, stores Stores, keys *orgkey.Keys, locks *Locks, keep PlanKeep, reg *metrics.Registry, logger *slog.Logger) []*river.PeriodicJob {
	river.AddWorker(workers, NewQuerylogWorker(pool, stores, keys, logger))
	river.AddWorker(workers, &recordingLockWorker{chunkAccess: chunkAccess{stores, keys}, pool: pool, locks: locks})
	river.AddWorker(workers, &recordingRetentionWorker{chunkAccess: chunkAccess{stores, keys}, pool: pool, locks: locks, keep: keep, metrics: reg})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(recordingRetentionSchedule,
			func() (river.JobArgs, *river.InsertOpts) { return RecordingRetentionArgs{}, nil },
			&river.PeriodicJobOpts{ID: "recording.retention"}),
	}
}
