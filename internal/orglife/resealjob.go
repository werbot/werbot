package orglife

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

const (
	// resealTries is how often a job that failed is repeated at once, within
	// about six minutes, before it waits for resealAgain.
	resealTries = 5
	// resealAgain is the wait before the values of an organization that could
	// not be moved are tried, and reported, again. A start of a server does not
	// wait for it.
	resealAgain = 24 * time.Hour
)

// ResealArgs is the orglife.reseal job of one organization.
type ResealArgs struct {
	Org uuid.UUID `json:"org_id"`
}

// Kind implements river.JobArgs.
func (ResealArgs) Kind() string { return "orglife.reseal" }

// liveStates leave out completed, discarded and cancelled: what such a job did
// may be needed again.
var liveStates = []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending,
	rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled}

// InsertOpts keeps one live job per organization, in the maintenance queue. They
// come in one batch for all organizations, so the other jobs of the queue go first.
func (ResealArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance, Priority: 4, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: liveStates}}
}

type resealWorker struct {
	river.WorkerDefaults[ResealArgs]
	pool   *pgxpool.Pool
	keys   *orgkey.Keys
	logger *slog.Logger
}

// RegisterReseal adds the orglife.reseal worker.
func RegisterReseal(workers *river.Workers, pool *pgxpool.Pool, keys *orgkey.Keys, logger *slog.Logger) {
	river.AddWorker(workers, &resealWorker{pool: pool, keys: keys, logger: logger})
}

// Timeout bounds one run below the rescue time. The next run goes on with what
// is left.
func (*resealWorker) Timeout(*river.Job[ResealArgs]) time.Duration {
	return jobs.RescueStuckJobsAfter - time.Minute
}

// Work moves the secrets of one organization. What cannot be moved is reported
// and tried again after resealAgain.
func (w *resealWorker) Work(ctx context.Context, job *river.Job[ResealArgs]) error {
	org := job.Args.Org
	res, err := Reseal(ctx, w.pool, w.keys, org)
	if res.Moved > 0 {
		w.logger.InfoContext(ctx, "secrets moved to the key of the organization", "org_id", org, "count", res.Moved)
	}
	if err != nil && !errors.Is(err, errOrgKey) && job.Attempt < resealTries {
		return err
	}
	if err == nil && len(res.Unmoved) == 0 {
		return nil
	}
	if err != nil {
		w.logger.ErrorContext(ctx, "secrets of an organization cannot be moved to its key", "org_id", org, "err", err)
	}
	for _, u := range res.Unmoved {
		w.logger.WarnContext(ctx, "stored secrets cannot be opened and stay as they are",
			"org_id", org, "table", u.Column.Table, "columns", u.Column.Ciphertexts, "count", u.Count, "err", u.Cause)
	}
	if err := ctx.Err(); err != nil {
		return err // stopping: River runs the job again
	}
	return river.JobSnooze(resealAgain)
}

var (
	// errNoLook means that a look did not go through: it queued and changed
	// nothing.
	errNoLook = errors.New("orglife: look for secrets to move")
	// errElsewhere is the errNoLook of a server while another one is looking.
	errElsewhere = errors.New("orglife: another server is looking")
)

// resealLock is the advisory lock of a look: "WERBOT" + 2, after
// db.BootstrapLock.
const resealLock int64 = 0x574552424f540002

// EnqueueReseal looks for secrets that still have an installation key and for
// data keys wrapped with a previous one, and queues an orglife.reseal job for
// every organization that has some. left is the number of these organizations.
// With now, jobs that wait for another try run at once.
//
// installation.resealed_key_id tells the result: the current installation key
// when nothing is left, NULL otherwise.
func EnqueueReseal(ctx context.Context, pool *pgxpool.Pool, client *river.Client[pgx.Tx], keyID string, now bool) (left int, err error) {
	var unclear error
	err = dbx.System(ctx, pool, dbx.ReasonBootstrap, func(tx pgx.Tx) error {
		var free bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", resealLock).Scan(&free); err != nil {
			return err
		}
		if !free {
			return errElsewhere
		}
		cols, uerr := SealedColumns(ctx, tx)
		orgs, err := orgsLeft(ctx, tx, cols, keyID)
		if err != nil {
			return err
		}
		left, unclear = len(orgs), uerr
		if err := queueReseal(ctx, tx, client, orgs, now); err != nil {
			return err
		}
		var done *string
		if left == 0 && unclear == nil {
			done = &keyID
		}
		_, err = tx.Exec(ctx, "UPDATE installation SET resealed_key_id = $1 WHERE resealed_key_id IS DISTINCT FROM $1", done)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errNoLook, err)
	}
	return left, unclear
}

// orgsLeft are the organizations with something to move, or to wrap with the
// installation key keyID.
func orgsLeft(ctx context.Context, tx pgx.Tx, cols []SealedColumn, keyID string) ([]uuid.UUID, error) {
	sql := "SELECT org_id FROM org_key WHERE wrap_key_id <> $1"
	for _, c := range cols {
		sql += fmt.Sprintf(" UNION SELECT org_id FROM %s WHERE %s", c.table(), c.left())
	}
	rows, err := tx.Query(ctx, sql, keyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

func queueReseal(ctx context.Context, tx pgx.Tx, client *river.Client[pgx.Tx], orgs []uuid.UUID, now bool) error {
	if len(orgs) == 0 {
		return nil
	}
	params := make([]river.InsertManyParams, len(orgs))
	for i, org := range orgs {
		params[i] = river.InsertManyParams{Args: ResealArgs{Org: org}}
	}
	res, err := client.InsertManyTx(ctx, tx, params)
	if err != nil || !now {
		return err
	}
	for _, r := range res {
		if !r.UniqueSkippedAsDuplicate {
			continue
		}
		if _, err := client.JobRetryTx(ctx, tx, r.Job.ID); err != nil {
			return err
		}
	}
	return nil
}
