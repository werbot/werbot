package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/recordings"
)

// jobInserter is the queue on s.Jobs for Recordings and access, which are built
// before the River client: the client takes the querylog.ingest worker.
type jobInserter struct{ s *services }

func (j jobInserter) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return j.s.Jobs.InsertTx(ctx, tx, args, opts)
}

// registerAuditExport adds the audit.export, audit.export.schedule,
// audit.partitions, audit.retention, querylog.ingest, recording.lock and
// recording.retention workers and returns their periodic jobs for jobs.NewClient. retention is
// config.AuditRetention; stores has each recording at its place, locks has the modules'
// recording lock hooks, whose holds keep recordings and audit events; those in the
// database (leftHolds) keep events too, and recordings when there is no hook; plans
// has the limits of the organizations, which can shorten both retentions.
func registerAuditExport(workers *river.Workers, d export.Deps, retention time.Duration, stores session.Stores, locks *session.Locks, plans *limits.Service) []*river.PeriodicJob {
	left := leftHolds(d.Pool)
	locks.WithoutHooks(func(ctx context.Context, orgID uuid.UUID) (bool, error) {
		windows, err := left(ctx)
		return slices.ContainsFunc(windows, func(w recordings.Window) bool { return w.OrgID == orgID }), err
	})
	locks.WithHolds(orglife.HoldsOf)
	holds := &audit.Holds{Lock: orglife.LockHoldWindows, Windows: func(ctx context.Context) ([]recordings.Window, error) {
		windows, err := left(ctx)
		if err != nil {
			return nil, err
		}
		of, err := locks.HoldWindows(ctx) // the modules add their hooks after this
		return append(windows, of...), err
	}}
	periodic := export.RegisterJobs(workers, d)
	periodic = append(periodic, audit.RegisterJobs(workers, d.Pool, retention, keepEvents(plans), holds, d.Metrics, d.Logger)...)
	return append(periodic, session.RegisterRecordingJobs(workers, d.Pool, stores, d.Keys, locks, keepRecordings(plans), d.Metrics, d.Logger)...)
}

// leftHolds returns the legal holds that a module left in the database, for a build
// that has none to ask: the retention keeps what they cover also after a move back
// from Enterprise.
func leftHolds(pool *pgxpool.Pool) func(context.Context) ([]recordings.Window, error) {
	return func(ctx context.Context) (windows []recordings.Window, err error) {
		err = dbx.System(ctx, pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
			windows, err = orglife.HoldWindows(ctx, tx)
			return err
		})
		return windows, err
	}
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
// ahead, which goose created only up to the month the migration ran, and the
// order of the export on this cluster.
func migrateRest(ctx context.Context, bpool *pgxpool.Pool) error {
	if err := jobs.Migrate(ctx, bpool); err != nil {
		return fmt.Errorf("river migrate: %w", err)
	}
	if err := audit.EnsurePartitions(ctx, bpool); err != nil {
		return err
	}
	cluster, _, err := system.Installation{Pool: bpool}.Cluster(ctx)
	if err != nil {
		return err
	}
	return audit.KeepOrder(ctx, bpool, cluster)
}
