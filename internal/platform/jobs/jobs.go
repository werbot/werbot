// Package jobs owns the River job queue: schema migration, queues and the client.
package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
)

const (
	// QueueDefault is River's default queue (10 workers).
	QueueDefault = river.QueueDefault
	// QueueEmail is separate so a hung SMTP server cannot occupy other queues' workers.
	QueueEmail = "email"
	// QueueFeeds runs blocklist.refresh and geoip.refresh; a hung feed cannot occupy default or email.
	QueueFeeds = "feeds"
	// QueueMaintenance runs housekeeping such as gateway.gc.
	QueueMaintenance = "maintenance"
	// QueueIdP runs idp.recheck; a slow identity provider cannot occupy other queues' workers.
	QueueIdP = "idp" //nolint:revive // name fixed by contract §1.2 (stage 14)
	// QueueExport runs audit.export and, of recordings in the storage of the
	// installation, querylog.ingest; a slow sink cannot occupy other queues' workers.
	QueueExport = "export"
	// QueueQuerylogOwn runs querylog.ingest of recordings in the own buckets of
	// organizations; a bucket that does not give its chunks back cannot occupy
	// the workers of export.
	QueueQuerylogOwn = "querylog_own"
	// QueueRecordings runs recording.retention, which takes up to 9 minutes when the
	// buckets of organizations are slow, and recording.lock of recordings in the
	// storage of the installation; they cannot occupy other queues' workers. An older
	// server queued them in maintenance, and locks in own buckets here, where they are
	// still worked.
	QueueRecordings = "recordings"
	// QueueRecordingsOwn runs recording.lock of recordings in the own buckets of
	// organizations, up to 9 minutes each when a bucket is slow; it cannot hold up the
	// locks and the retention of the others. An organization has half of its workers
	// (session.ownLocksEach).
	QueueRecordingsOwn = "recordings_own"
	// QueueOrgExport runs orglife.export, for up to 6 hours, of organizations
	// without an own bucket.
	QueueOrgExport = "org_export"
	// QueueOrgExportOwn runs orglife.export of organizations with an own bucket and
	// orglife.purge_own, which deletes old exports there; a slow bucket cannot hold
	// up the exports of the others or maintenance.
	QueueOrgExportOwn = "org_export_own"
)

// RescueStuckJobsAfter is how long a job may stay running before River
// retries it: the job of a replica that crashed. Every worker's Timeout
// stays below it, so a live job is never run twice; a unique job (one
// audit.export per sink) is blocked at most this long.
//
// The one exception is orglife.export, which can take 6 hours. River asks the
// worker for its Timeout and leaves a job alone until that is over too, whichever
// server of this version runs it. So a live export is not run twice either, but
// one of a server that crashed starts again only when its Timeout and the pause
// after the attempt have passed, and never when that was the last attempt. The
// leader of the servers does this: one before 1.3 does not know the job and
// discards it after RescueStuckJobsAfter, also while it runs.
const RescueStuckJobsAfter = 10 * time.Minute

// SoftStopTimeout is how long Stop waits for running jobs before it cancels
// them (River then makes them available again). A replica that stops never
// leaves a job running, which would block a unique job (audit.export of a
// sink) until RescueStuckJobsAfter; it stays below serve's 10 s River stop.
const SoftStopTimeout = 5 * time.Second

// queues is the only place for MaxWorkers.
var queues = map[string]river.QueueConfig{
	QueueDefault:       {MaxWorkers: 10},
	QueueEmail:         {MaxWorkers: 2},
	QueueFeeds:         {MaxWorkers: 1},
	QueueMaintenance:   {MaxWorkers: 2},
	QueueIdP:           {MaxWorkers: 2},
	QueueExport:        {MaxWorkers: 4},
	QueueQuerylogOwn:   {MaxWorkers: 2},
	QueueRecordings:    {MaxWorkers: 2},
	QueueRecordingsOwn: {MaxWorkers: 4},

	QueueOrgExport:    {MaxWorkers: 1},
	QueueOrgExportOwn: {MaxWorkers: 2},
}

// Migrate applies the River schema. Call it only from bootstrap under
// db.BootstrapLock (and from the dbtest template): River does not lock itself.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	m, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return err
	}
	_, err = m.Migrate(ctx, rivermigrate.DirectionUp, nil)
	return err
}

// SchemaVersion is the latest River migration version of the linked River.
func SchemaVersion() int {
	m, err := rivermigrate.New(riverpgxv5.New(nil), nil)
	if err != nil {
		panic(err) // only a nil driver fails; riverpgxv5.New never returns one
	}
	all := m.AllVersions()
	return all[len(all)-1].Version
}

// Pending returns the versions of the River schema that Migrate would apply,
// ascending. It only reads. A database with a version that the linked River
// does not know is an error.
func Pending(ctx context.Context, pool *pgxpool.Pool) ([]int64, error) {
	m, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return nil, err
	}
	applied, err := m.ExistingVersions(ctx)
	if err != nil {
		return nil, fmt.Errorf("river schema: %w", err)
	}
	var pending []int64
	for _, v := range m.AllVersions() {
		if !slices.ContainsFunc(applied, func(a rivermigrate.Migration) bool { return a.Version == v.Version }) {
			pending = append(pending, int64(v.Version))
		}
	}
	return pending, nil
}

// NewClient builds a River client over pool. A job's queue comes from its
// args' InsertOpts; without it, QueueDefault. mw wrap every job in order
// (river.Config.Middleware).
func NewClient(pool *pgxpool.Pool, workers *river.Workers, periodic []*river.PeriodicJob, logger *slog.Logger, mw ...rivertype.Middleware) (*river.Client[pgx.Tx], error) {
	return river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:       queues,
		Workers:      workers,
		PeriodicJobs: periodic,
		Logger:       logger,
		Middleware:   mw,
		// Sealed e-mails and other done jobs go after 1h, not the 24h default.
		CompletedJobRetentionPeriod: time.Hour,
		RescueStuckJobsAfter:        RescueStuckJobsAfter,
		SoftStopTimeout:             SoftStopTimeout,
	})
}
