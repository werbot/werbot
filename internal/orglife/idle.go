package orglife

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/jobs"
)

const (
	// IdleAfter is how long nobody has used an organization before its owners get the
	// letter that it will be deleted.
	IdleAfter = 90 * 24 * time.Hour
	// IdleNotice is how long the owners have from that letter on.
	IdleNotice = 14 * 24 * time.Hour
	// idleMemory is how long a letter counts: without a deletion by then a new one goes out.
	idleMemory = 2 * IdleNotice
	// idlePerRun is how many organizations one run warns or deletes.
	idlePerRun = 500
	// idleTimeout bounds a run, idleTurn the work on one organization. The next day does
	// what is left.
	idleTimeout = 5 * time.Minute
	idleTurn    = 30 * time.Second

	// idleCountAction is the event of the installation that remembers the first run.
	idleCountAction = "instance.idle_count"
)

// IdlePlan is the plan of an organization, asked for a deletion (limits.Org).
type IdlePlan interface {
	Free() bool
	// Confirmed is an error once the plan is out of date.
	Confirmed() error
}

// IdleDeps is what the deletion of idle organizations needs of the other domains.
type IdleDeps struct {
	// Cloud reports whether the installation is a cloud; elsewhere nothing is idle.
	Cloud func() bool
	// Plan asks the source of the plans again (limits.Service.ForDeletion).
	Plan func(ctx context.Context, orgID uuid.UUID) (IdlePlan, error)
	// Send hands an email to the mail server and returns nil once that has accepted it.
	// nil: the installation has no mail server, so nobody can be warned.
	Send func(ctx context.Context, to, template string, data map[string]string) error
	// Emails queues the email about a deletion in its transaction.
	Emails interface {
		EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error
	}
	WebURL string
}

// Idle deletes the organizations on the plan Free that nobody uses: it warns their
// owners, and IdleNotice after a letter has left it marks them for deletion, as an owner
// does. An owner can bring them back. idleRule says which organizations it takes.
type Idle struct {
	life   *Lifecycle
	deps   IdleDeps
	logger *slog.Logger
	perRun int
}

// NewIdle returns the deletion of idle organizations by life.
func NewIdle(life *Lifecycle, deps IdleDeps, logger *slog.Logger) *Idle {
	return &Idle{life: life, deps: deps, logger: logger, perRun: idlePerRun}
}

// IdleArgs is the orglife.idle job, which looks at all organizations once a day.
type IdleArgs struct{}

// Kind implements river.JobArgs.
func (IdleArgs) Kind() string { return "orglife.idle" }

// InsertOpts keeps one live job in the maintenance queue. It has one attempt: the job of
// the next day is the next one.
func (IdleArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueMaintenance, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByState: liveStates}}
}

type idleWorker struct {
	river.WorkerDefaults[IdleArgs]
	idle *Idle
}

// Timeout implements river.Worker.
func (*idleWorker) Timeout(*river.Job[IdleArgs]) time.Duration { return idleTimeout }

// Work implements river.Worker.
func (w *idleWorker) Work(ctx context.Context, _ *river.Job[IdleArgs]) error { return w.idle.Run(ctx) }

// RegisterIdle adds the workers of orglife.idle and orglife.idle_notice and returns the
// periodic job. It runs on start too: what it did is in the audit log, so a restart
// repeats and shortens nothing.
func RegisterIdle(workers *river.Workers, i *Idle) []*river.PeriodicJob {
	river.AddWorker(workers, &idleWorker{idle: i})
	river.AddWorker(workers, &idleNoticeWorker{idle: i})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(river.PeriodicInterval(24*time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return IdleArgs{}, nil },
			&river.PeriodicJobOpts{ID: "orglife.idle", RunOnStart: true}),
	}
}

// Run warns the owners of the idle organizations and deletes those whose time is over. The
// first run only counts them, and the next 24 hours nothing happens, so that an operator
// can see the number first (instance.idle_count). Without that event it counts once more.
func (i *Idle) Run(ctx context.Context) error {
	if !i.deps.Cloud() {
		return nil
	}
	if i.deps.Send == nil {
		i.logger.WarnContext(ctx, "idle organizations are not deleted: without a mail server nobody can be warned")
		return nil
	}
	var counted *bool // over a day ago; nil: never
	if err := i.life.system(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT max(created_at) <= now() - interval '24 hours' FROM audit_event WHERE org_id IS NULL AND action = $1", idleCountAction).Scan(&counted)
	}); err != nil {
		return fmt.Errorf("orglife: idle: look for the first run: %w", err)
	}
	switch {
	case counted == nil:
		return i.count(ctx)
	case !*counted:
		return nil
	}
	done, left, err := i.each(ctx, i.perRun, i.take)
	if err != nil {
		return err
	}
	if done > 0 || left > 0 {
		i.logger.InfoContext(ctx, "idle organizations: run ended", "warned_or_deleted", done, "left_for_the_next_run", left)
	}
	return nil
}

// count is the first run: it writes down how many organizations the next ones would take.
// A run that breaks off writes nothing, so the next one is the first again.
func (i *Idle) count(ctx context.Context) error {
	n, left, err := i.each(ctx, 0, func(ctx context.Context, c idleOrg) (bool, error) {
		err := i.ready(ctx, c.id, func(pgx.Tx, idleOrg) error { return nil })
		return err == nil, err
	})
	if err != nil {
		return err
	}
	if err := i.life.system(ctx, func(tx pgx.Tx) error {
		return auditlog.Write(ctx, tx, auditlog.Event{ActorKind: "system", Action: idleCountAction, TargetType: "installation",
			Data: map[string]any{"organizations": n, "not_checked": left}})
	}); err != nil {
		return fmt.Errorf("orglife: idle: record the first run: %w", err)
	}
	i.logger.InfoContext(ctx, "idle organizations counted: from tomorrow their owners get a letter, nothing is deleted without one",
		"organizations", n, "not_checked", left)
	return nil
}

// each calls fn for the organizations of idleRule, in an order that changes, until it has
// worked on limit of them (0: all) or the time of ctx leaves no whole turn. One that fails
// is logged and leaves the others alone. left counts those that fn has not seen.
func (i *Idle) each(ctx context.Context, limit int, fn func(context.Context, idleOrg) (bool, error)) (done, left int, err error) {
	orgs, err := i.candidates(ctx)
	if err != nil {
		return 0, 0, err
	}
	for n, c := range orgs {
		if limit > 0 && done == limit || !leavesTurn(ctx) {
			return done, len(orgs) - n, nil
		}
		turn, cancel := context.WithTimeout(ctx, idleTurn)
		worked, err := fn(turn, c)
		cancel()
		if ctx.Err() != nil {
			return done, len(orgs) - n, ctx.Err()
		}
		if worked {
			done++
		}
		if err != nil && !errors.Is(err, errNotIdle) {
			i.logger.WarnContext(ctx, "an idle organization is left alone", "org_id", c.id, "err", err)
		}
	}
	return done, 0, nil
}

// leavesTurn reports whether ctx has the time for a whole turn.
func leavesTurn(ctx context.Context) bool {
	end, ok := ctx.Deadline()
	return !ok || time.Until(end) >= idleTurn
}

// take warns the owners of c or deletes it, whichever is due.
func (i *Idle) take(ctx context.Context, c idleOrg) (worked bool, err error) {
	switch c.stage {
	case idleUnwarned:
		err = i.ready(ctx, c.id, func(tx pgx.Tx, now idleOrg) error {
			if now.stage != idleUnwarned {
				return errNotIdle
			}
			return i.warn(ctx, tx, c.id)
		})
	case idleDue:
		err = i.delete(ctx, c.id)
	default:
		return false, nil
	}
	return err == nil, err
}
