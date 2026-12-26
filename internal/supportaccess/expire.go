package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

const (
	// ExpireInterval is how often support.expire runs, and how long one run takes at
	// most.
	ExpireInterval = time.Minute
	// requestWait bounds each transaction of a run.
	requestWait = 10 * time.Second
	// lockWait bounds each wait for a lock in it, so that an organization that somebody
	// blocks costs the others a second.
	lockWait = "1s"
	// reasonEnded is the terminate reason of the live sessions
	// (identity.TerminateReasonSupport).
	reasonEnded = "support_access"
)

// ExpireArgs is the support.expire job, which looks at all organizations.
type ExpireArgs struct{}

// Kind implements river.JobArgs.
func (ExpireArgs) Kind() string { return "support.expire" }

// InsertOpts keeps one live job with one attempt: the job of the next minute is the
// next one. It runs in the default queue, which it shares only with the summaries of the
// chat channels, and goes before them: jobs that wait for something blocked can fill the two
// workers of maintenance.
func (ExpireArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled}}}
}

type expireWorker struct {
	river.WorkerDefaults[ExpireArgs]
	s *Service
}

// Timeout implements river.Worker.
func (*expireWorker) Timeout(*river.Job[ExpireArgs]) time.Duration { return ExpireInterval }

func (w *expireWorker) Work(ctx context.Context, _ *river.Job[ExpireArgs]) error {
	return w.s.Expire(ctx)
}

// RegisterJobs adds the support.expire worker and returns its periodic job.
func RegisterJobs(workers *river.Workers, s *Service) []*river.PeriodicJob {
	river.AddWorker(workers, &expireWorker{s: s})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(river.PeriodicInterval(ExpireInterval),
			func() (river.JobArgs, *river.InsertOpts) { return ExpireArgs{}, nil },
			&river.PeriodicJobOpts{ID: "support.expire", RunOnStart: true}),
	}
}

// Expire closes the requests that nobody has decided about in time and the accesses
// that have ended by the time or because the membership is disabled (DueRequests), asks
// to end the live sessions that an ended access has left, and records the emails that
// River gave up without telling MailFailed. Each request has transactions of its own:
// what fails for one is in the error and leaves the others alone.
//
// It only cleans up: an access that has ended opens nothing, whenever this runs. The
// live sessions wait for it, or for the next snapshot of their gateway.
func (s *Service) Expire(ctx context.Context) error {
	var due []dbq.DueRequestsRow
	var left []dbq.SessionsLeftRow
	var lost []uuid.UUID
	if err := dbx.System(ctx, s.cfg.Pool, dbx.ReasonSupport, func(tx pgx.Tx) (err error) {
		if due, err = dbq.New(tx).DueRequests(ctx, nil); err != nil {
			return err
		}
		if left, err = dbq.New(tx).SessionsLeft(ctx); err != nil {
			return err
		}
		lost, err = lostMails(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	orgs := map[uuid.UUID]uuid.UUID{} // by request
	for _, r := range due {
		orgs[r.ID] = r.OrgID
	}
	for _, r := range left {
		orgs[r.ID] = r.OrgID
	}
	errs := []error{s.inTurns(ctx, orgs)}
	for _, id := range lost {
		errs = append(errs, s.one(ctx, func(ctx context.Context, tx pgx.Tx) error { return mailFailed(ctx, tx, id) }))
	}
	return errors.Join(errs...)
}

// inTurns asks the live sessions of the requests to end, a portion of each request in
// turn, and closes the due ones that have no more: one with many sessions holds up the
// others for a portion and not for all of them. orgs are the organizations by request.
// The order is another one each time, that of a map: requests that take the time of a run
// do not keep it from the same others for good.
func (s *Service) inTurns(ctx context.Context, orgs map[uuid.UUID]uuid.UUID) error {
	var errs []error
	for len(orgs) > 0 {
		for id, org := range orgs {
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
			more, err := s.turn(ctx, org, id)
			errs = append(errs, err)
			if !more {
				delete(orgs, id)
			}
		}
	}
	return errors.Join(errs...)
}

// turn is one turn of the request id of org in inTurns; more: it needs another one.
func (s *Service) turn(ctx context.Context, org, id uuid.UUID) (more bool, err error) {
	err = s.one(ctx, func(ctx context.Context, tx pgx.Tx) (err error) {
		more, err = s.cfg.Sessions.TerminateSupportSessions(ctx, tx, org, id, reasonEnded)
		return err
	})
	if err != nil {
		return false, err
	}
	if more {
		return true, nil
	}
	return false, s.one(ctx, func(ctx context.Context, tx pgx.Tx) error { return s.closeDue(ctx, tx, id) })
}

// one runs fn in a transaction with a time of its own.
func (s *Service) one(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, requestWait)
	defer cancel()
	return dbx.System(ctx, s.cfg.Pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+lockWait+"'"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// closeDue closes the request id if it is still due. Another server that is at it, or
// anybody else who has the account, leaves it to the next run.
func (s *Service) closeDue(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	q := dbq.New(tx)
	if _, err := q.LockRequesterOf(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	due, err := q.DueRequests(ctx, &id)
	if err != nil || len(due) == 0 {
		return err
	}
	row, err := q.GetRequest(ctx, id)
	if err != nil {
		return err
	}
	if _, err := s.close(ctx, tx, fromRow(row), byTheSystem(row.Status, due[0].Reason)); err != nil {
		return fmt.Errorf("supportaccess: end %s: %w", id, err)
	}
	return nil
}

// lostMails are the requests with an email that River has given up and whose
// MailFailed nobody has called: the server stopped during the last attempt. River
// keeps such a job for a day at least.
func lostMails(ctx context.Context, tx pgx.Tx) ([]uuid.UUID, error) {
	rows, _ := tx.Query(ctx, `SELECT r.id FROM support_access_request r WHERE r.mail_failed_at IS NULL AND EXISTS (
		SELECT FROM river_job j WHERE j.kind = 'send_email' AND j.state IN ('cancelled', 'discarded') AND j.args->>'ref' = r.id::text)`)
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}
