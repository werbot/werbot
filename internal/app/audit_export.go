package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// jobInserter is session's queue on s.Jobs for Recordings, which is built
// before the River client: the client takes the querylog.ingest worker.
type jobInserter struct{ s *services }

func (j jobInserter) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return j.s.Jobs.InsertTx(ctx, tx, args, opts)
}

// registerAuditExport adds the audit.export, audit.export.schedule,
// audit.partitions, audit.retention, querylog.ingest, recording.lock and
// recording.retention workers and returns their periodic jobs for jobs.NewClient. retention is
// config.AuditRetention; store holds the recordings, stores each at its place, locks has the modules'
// recording lock hooks, whose holds keep recordings and audit events; plans
// has the limits of the organizations, which can shorten both retentions.
func registerAuditExport(workers *river.Workers, d export.Deps, retention time.Duration, store session.RecordingStore, stores session.Stores, locks *session.Locks, plans *limits.Service) []*river.PeriodicJob {
	periodic := export.RegisterJobs(workers, d)
	periodic = append(periodic, audit.RegisterJobs(workers, d.Pool, retention, keepEvents(plans), locks.HoldWindows, d.Logger)...)
	return append(periodic, session.RegisterRecordingJobs(workers, d.Pool, store, stores, d.Keys, locks, keepRecordings(plans), d.Metrics, d.Logger)...)
}

// keepEvents is the retention limit of audit and query events by plan. The
// source of plans is registered later, when the modules initialize; it is
// asked in every call.
func keepEvents(plans *limits.Service) audit.PlanKeep {
	return func(ctx context.Context, orgID uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), error) {
		org, err := plans.ForDeletion(ctx, orgID)
		return retentionOf(org, sdk.LimitAuditRetentionDays), err
	}
}

// keepRecordings is keepEvents for recordings.
func keepRecordings(plans *limits.Service) session.PlanKeep {
	return func(ctx context.Context, orgID uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), func() error, error) {
		org, err := plans.ForDeletion(ctx, orgID)
		return retentionOf(org, sdk.LimitRecordingRetentionDays), org.Confirmed, err
	}
}

func retentionOf(org limits.Org, l sdk.Limit) func(context.Context, pgx.Tx, time.Duration) (time.Duration, error) {
	return func(ctx context.Context, tx pgx.Tx, setting time.Duration) (time.Duration, error) {
		return org.Retention(ctx, tx, l, setting)
	}
}

// migrateRest is bootstrap step (2): the River schema, then the monthly
// partitions of audit_event and query_event from this month through three
// ahead, which goose created only up to the month the migration ran.
func migrateRest(ctx context.Context, bpool *pgxpool.Pool) error {
	if err := jobs.Migrate(ctx, bpool); err != nil {
		return fmt.Errorf("river migrate: %w", err)
	}
	return audit.EnsurePartitions(ctx, bpool)
}
