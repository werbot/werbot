package orgdomain

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/orgdomain/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

const (
	// checkPage is the number of domains Check reads at once.
	checkPage = 500
	// CheckEvery is the period of the org_domain.check job: a domain is due
	// RecheckEvery after its last check, and the hourly run after that picks
	// it up, however early or late the runs start.
	CheckEvery = time.Hour
	// CheckTimeout bounds one run (River's default is 1 min). It stays below
	// jobs.RescueStuckJobsAfter, so a live run is never rescued; a run cut
	// short goes on with the oldest checks next time.
	CheckTimeout = 9 * time.Minute
)

// checkUniqueStates leave out completed, discarded, cancelled and retryable:
// the next hourly run starts once the last one ended, or failed and waits for
// its retry (whose backoff grows to days, and a recheck must not wait for it:
// River then discards the old retry or runs it alone). Two runs never work
// side by side (each holds one of the two maintenance workers).
var checkUniqueStates = []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending,
	rivertype.JobStateRunning, rivertype.JobStateScheduled}

// CheckArgs is the org_domain.check job.
type CheckArgs struct{}

// Kind implements river.JobArgs.
func (CheckArgs) Kind() string { return "org_domain.check" }

// InsertOpts keeps one live run, in the maintenance queue.
func (CheckArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance, UniqueOpts: river.UniqueOpts{ByState: checkUniqueStates}}
}

// CheckWorker runs Check.
type CheckWorker struct {
	river.WorkerDefaults[CheckArgs]
	S *Service
}

// Timeout implements river.Worker.
func (*CheckWorker) Timeout(*river.Job[CheckArgs]) time.Duration { return CheckTimeout }

// Work implements river.Worker.
func (w *CheckWorker) Work(ctx context.Context, _ *river.Job[CheckArgs]) error {
	_, _, err := w.S.Check(ctx, time.Now())
	return err
}

// RegisterJobs adds the org_domain.check worker and returns its periodic job
// (every CheckEvery and at start, run by the River leader) for
// jobs.NewClient. Start counts: a replica that restarts at least daily would
// never reach a run on the timer.
func RegisterJobs(workers *river.Workers, s *Service) []*river.PeriodicJob {
	river.AddWorker(workers, &CheckWorker{S: s})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(river.PeriodicInterval(CheckEvery),
			func() (river.JobArgs, *river.InsertOpts) { return CheckArgs{}, nil },
			&river.PeriodicJobOpts{ID: "org_domain.check", RunOnStart: true}),
	}
}

// Check looks the TXT record of every verified domain of every organization
// up again when its last check is RecheckEvery old at now, the oldest first,
// and returns how many domains it looked up and how many lost their
// verification. Every lookup moves checked_at, so each page is read from the
// top and the run ends when none is due; a run cut short goes on with the
// oldest ones next time. A found record clears missing_since. A missing
// record, or no answer from DNS, starts it when it is empty; the verification
// ends (org_domain.unverify) at the first such check UnverifyAfter after it.
// Lookups run outside any transaction, and a write applies only to the row as
// read, so a change meanwhile wins.
func (s *Service) Check(ctx context.Context, now time.Time) (checked, unverified int, err error) {
	for {
		var page []dbq.ListDueRow
		err = dbx.System(ctx, s.pool, dbx.ReasonDomains, func(tx pgx.Tx) (err error) {
			page, err = dbq.New(tx).ListDue(ctx, dbq.ListDueParams{Due: now.Add(-RecheckEvery), PageSize: checkPage})
			return err
		})
		if err != nil || len(page) == 0 {
			return checked, unverified, err
		}
		written := 0
		// ponytail: one domain after the other; in parallel when the domains pass 10 000 (L8, stage 52)
		for _, d := range page {
			moved, lost, err := s.recheck(ctx, now, d)
			if err != nil {
				return checked, unverified, err
			}
			checked++
			if moved {
				written++
			}
			if lost {
				unverified++
			}
		}
		if written == 0 { // every row changed meanwhile and stays due: a loop that would never end
			return checked, unverified, nil
		}
	}
}

// recheck looks d up and writes the answer: moved is true when the write took
// effect, lost when d lost its verification. A canceled ctx is no answer of
// DNS: the lookup, and with it the write, fails. A missing record
// (apperr.ErrFailedPrecondition) and no answer (apperr.ErrUnavailable) treat
// the domain alike, but the log tells them apart.
func (s *Service) recheck(ctx context.Context, now time.Time, d dbq.ListDueRow) (moved, lost bool, err error) {
	switch err = s.checkTXT(ctx, Domain{Domain: d.Domain, Token: d.Token}); {
	case err == nil:
		moved, err = s.found(ctx, now, d)
		return moved, false, err
	case errors.Is(err, apperr.ErrFailedPrecondition):
		return s.missing(ctx, now, d, "txt_missing")
	case errors.Is(err, apperr.ErrUnavailable):
		return s.missing(ctx, now, d, "dns_unavailable")
	}
	return false, false, err
}

func (s *Service) found(ctx context.Context, now time.Time, d dbq.ListDueRow) (moved bool, err error) {
	err = dbx.System(ctx, s.pool, dbx.ReasonDomains, func(tx pgx.Tx) error {
		n, err := dbq.New(tx).MarkFound(ctx, dbq.MarkFoundParams{ID: d.ID, Now: now, Read: d.CheckedAt})
		moved = n > 0
		return err
	})
	return moved && err == nil, err
}

// missing records the miss of d and logs it when it ended the verification.
func (s *Service) missing(ctx context.Context, now time.Time, d dbq.ListDueRow, reason string) (moved, lost bool, err error) {
	err = dbx.System(ctx, s.pool, dbx.ReasonDomains, func(tx pgx.Tx) error {
		r, err := dbq.New(tx).MarkMissing(ctx, dbq.MarkMissingParams{ID: d.ID, Now: now, Cutoff: now.Add(-UnverifyAfter), Read: d.CheckedAt})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // changed meanwhile
		}
		if err != nil {
			return err
		}
		moved, lost = true, r.Lost
		if !lost {
			return nil
		}
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &r.OrgID, ActorKind: "system", Action: "org_domain.unverify",
			TargetType: "org_domain", TargetID: d.ID.String(), Data: map[string]any{"domain": r.Domain, "reason": reason}})
	})
	if err != nil {
		return false, false, err
	}
	return moved, lost, nil
}
