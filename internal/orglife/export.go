package orglife

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

const (
	// ExportTTL is how long a finished export can be downloaded.
	ExportTTL = 7 * 24 * time.Hour
	// ExportTimeout bounds one attempt at an export. One that needs longer
	// fails: another attempt would need as long. One that stands still ends
	// earlier (exportProgress).
	ExportTimeout = 6 * time.Hour

	// recordingTries is how often an attempt reads one recording, recordingPause
	// the time between: enough for a request that was lost, not for an outage.
	recordingTries = 3
	recordingPause = 10 * time.Second
)

// exportWaits are the pauses after a failed attempt, so an export has one attempt
// more. A storage or a database that is back within about four hours costs no
// export, and one that is broken for good ends it.
var exportWaits = [...]time.Duration{time.Minute, 10 * time.Minute, time.Hour, 3 * time.Hour}

var (
	errOtherQueue = errors.New("orglife: export: the job belongs to the other queue")
	errTooSlow    = errors.New("orglife: export: too slow")
)

// ExportArgs is the orglife.export job of the row ExportID of org_export. Insert
// it with the queue that Stores.exportQueue names.
type ExportArgs struct {
	Org      uuid.UUID `json:"org_id"`
	ExportID uuid.UUID `json:"export_id"`
}

// Kind implements river.JobArgs.
func (ExportArgs) Kind() string { return "orglife.export" }

// InsertOpts keeps one live job per export and queue: a job that moves to the
// other queue inserts the next one while it still runs.
func (ExportArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueOrgExport, MaxAttempts: len(exportWaits) + 1,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByQueue: true, ByState: liveStates}}
}

// exportQueue is the queue of an export of orgID. An organization with an own
// bucket has the other one, also when its plan sends new recordings to the
// installation: the export reads the older ones from that bucket, and a slow
// bucket must not hold up the exports of other organizations.
func (s *Stores) exportQueue(ctx context.Context, orgID uuid.UUID) (string, error) {
	switch _, err := s.settings(ctx, orgID); {
	case errors.Is(err, errNoStorage):
		return jobs.QueueOrgExport, nil
	case err != nil:
		return "", err
	}
	return jobs.QueueOrgExportOwn, nil
}

// recordingReader is session.Recordings.
type recordingReader interface {
	Chunks(ctx context.Context, orgID, sessionID uuid.UUID, fn func(seq int, gz []byte) error) error
	ManifestBody(ctx context.Context, orgID, sessionID uuid.UUID) ([]byte, error)
}

// Exports is the worker of orglife.export.
type Exports struct {
	river.WorkerDefaults[ExportArgs]
	pool    *pgxpool.Pool
	keys    *orgkey.Keys
	stores  *Stores
	rec     recordingReader
	tmpDir  string
	temp    func(dir string) (tempFile, error) // namelessFile
	logger  *slog.Logger
	timeout time.Duration // ExportTimeout
	pause   time.Duration // recordingPause
}

// NewExports returns the worker of orglife.export. dataDir holds its temporary
// files, one at a time: the largest table, month of events or recording.
func NewExports(pool *pgxpool.Pool, keys *orgkey.Keys, stores *Stores, rec recordingReader, dataDir string, logger *slog.Logger) *Exports {
	return &Exports{pool: pool, keys: keys, stores: stores, rec: rec, tmpDir: dataDir, temp: namelessFile, logger: logger,
		timeout: ExportTimeout, pause: recordingPause}
}

// Timeout is above ExportTimeout by the time that a server which did not answer
// is given for any job: an attempt that ran out of time aborts its upload,
// deletes the object and stores the result in it, which takes less. River starts
// a job that seems stuck again only after its Timeout, so a live export never runs
// twice. jobs.RescueStuckJobsAfter says when that does not hold.
func (*Exports) Timeout(*river.Job[ExportArgs]) time.Duration {
	return ExportTimeout + jobs.RescueStuckJobsAfter
}

// NextRetry counts from the last attempt back, since a job that moved goes on
// with the attempts that were left.
func (*Exports) NextRetry(job *river.Job[ExportArgs]) time.Time {
	left := min(max(job.MaxAttempts-job.Attempt, 1), len(exportWaits))
	return time.Now().Add(exportWaits[len(exportWaits)-left])
}

// Work makes the export from the beginning at each attempt. A stop of the server
// costs none: River gives it back. When ready exports need a lost key, any other
// attempt would end the same for days, so the first one ends the export.
func (e *Exports) Work(ctx context.Context, job *river.Job[ExportArgs]) error {
	err := e.attempt(ctx, job)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errOtherQueue):
		return e.move(ctx, job)
	case errors.Is(ctx.Err(), context.Canceled):
		return fmt.Errorf("orglife: export stopped: %w", ctx.Err())
	}
	err = withoutRows(err)
	var refused *time.Time
	if failureCode(err) == failKeyLost {
		refused = refusedUntil(ctx, e.pool, job.Args.Org)
	}
	if job.Attempt < job.MaxAttempts && refused == nil && !endsExport(err) {
		e.logger.WarnContext(ctx, "organization export: attempt failed", "org_id", job.Args.Org, "export_id", job.Args.ExportID,
			"attempt", job.Attempt, "of", job.MaxAttempts, "err", err)
		return err
	}
	return e.giveUp(ctx, job.Args, err, refused)
}

func (e *Exports) attempt(ctx context.Context, job *river.Job[ExportArgs]) error {
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	queue, err := e.stores.exportQueue(ctx, job.Args.Org)
	if err == nil && queue != job.Queue {
		err = errOtherQueue
	}
	if err == nil {
		err = e.run(ctx, job)
	}
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: not done after %s: %w", errTooSlow, e.timeout, err)
	}
	return err
}

// run makes the export of job, unless it is over or gone.
func (e *Exports) run(ctx context.Context, job *river.Job[ExportArgs]) error {
	a := job.Args
	t, err := e.begin(ctx, a)
	if err != nil || t == nil {
		return err
	}
	size, skipped, err := e.upload(ctx, a, t, job.Queue == jobs.QueueOrgExportOwn)
	if err != nil {
		return err
	}
	err = e.unchanged(ctx, a, t)
	unreadable := err != nil
	if !unreadable {
		err = e.finish(ctx, a, t, size, skipped)
		unreadable = errors.Is(err, errBucketWent)
	}
	switch {
	case unreadable:
		_, removeErr := e.remove(ctx, t.bucket, a) // later its bucket may be out of reach
		return errors.Join(err, removeErr)
	case errors.Is(err, errExportGone):
		_, err = e.remove(ctx, t.bucket, a) // the row, if there is one, still has the place
	}
	return err
}

// move puts the export into the other queue, with the attempts that are left:
// this one did not count. The settings of the own bucket decide the queue each
// time, so a job moves only when they came or went since its last one.
func (e *Exports) move(ctx context.Context, job *river.Job[ExportArgs]) error {
	queue := jobs.QueueOrgExportOwn
	if job.Queue == queue {
		queue = jobs.QueueOrgExport
	}
	return dbx.InOrg(ctx, e.pool, job.Args.Org, uuid.Nil, func(tx pgx.Tx) error {
		opts := &river.InsertOpts{Queue: queue, MaxAttempts: job.MaxAttempts - job.Attempt + 1}
		if _, err := river.ClientFromContext[pgx.Tx](ctx).InsertTx(ctx, tx, job.Args, opts); err != nil {
			return err
		}
		_, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job)
		return err
	})
}

// giveUp ends the export as failed. When the storage does not let its object go,
// the row keeps the place. refused is the date until which a lost key refuses every
// export, or nil; the log and the audit log have it.
func (e *Exports) giveUp(ctx context.Context, a ExportArgs, cause error, refused *time.Time) error {
	code := failureCode(cause)
	data, line := map[string]any{"code": code}, []any{"org_id", a.Org, "export_id", a.ExportID, "code", code}
	if refused != nil {
		data["refused_until"] = refused.Format(time.RFC3339)
		line = append(line, "refused_until", data["refused_until"])
	}
	e.logger.ErrorContext(ctx, "organization export failed", append(line, "err", cause)...)
	if code == failDiskFull {
		e.logger.ErrorContext(ctx, "the disk of this server is full: free space in the data directory and its recordings, or keep recordings in a bucket", "directory", e.tmpDir)
	}
	if _, err := e.clean(ctx, a); err != nil {
		e.logger.WarnContext(ctx, "organization export: the storage may still have an object of a failed export",
			"org_id", a.Org, "export_id", a.ExportID, "err", withoutRows(err))
	}
	err := dbx.InOrg(ctx, e.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		_, err := failWith(ctx, tx, a, data)
		return err
	})
	return river.JobCancel(errors.Join(cause, withoutRows(err)))
}

// withoutRows is err without the text of the database, which can quote a value.
func withoutRows(err error) error {
	refused, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), refused.Error(), "database error "+refused.Code))
}
