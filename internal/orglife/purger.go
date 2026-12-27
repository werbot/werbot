package orglife

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk/recordings"
)

const (
	// HookTimeout bounds one call of a hook of a module.
	HookTimeout = 30 * time.Second
	// HookRetryFor is how long a purge waits for a hook that fails.
	HookRetryFor = 7 * 24 * time.Hour
	// hookPause ends a row of failures: a purge that nothing else stops calls its hooks
	// every hour, and one that was postponed asks again after a day (postponed).
	hookPause = 48 * time.Hour
	// orgTurn bounds the work on one organization in one run.
	orgTurn = 5 * time.Minute
	// recordWait bounds the note of what a run did, also when its time is over.
	recordWait = 5 * time.Second
)

// errNotDue means that an organization is not to be purged any more: it was
// restored since the list was read, its date moved, or it is gone.
var errNotDue = errors.New("orglife: purge: not due")

// PurgeHook is fn of sdk.Host.OnOrgPurge.
type PurgeHook = func(ctx context.Context, orgID uuid.UUID) (left map[string]any, err error)

// PurgeDeps is what a purge needs of the other domains.
type PurgeDeps struct {
	// Holds are the legal holds of all organizations (session.Locks.HoldWindows).
	Holds func(ctx context.Context) ([]recordings.Window, error)
	// Hooks are those of the modules, with the name of each (modules.Host.PurgeHooks).
	Hooks func() iter.Seq2[string, PurgeHook]
	// DeleteAccounts deletes in tx those of users who belong to no organization any
	// more (identity.Service.DeleteOrphanedAccounts).
	DeleteAccounts func(ctx context.Context, tx pgx.Tx, users []uuid.UUID) (int, error)
}

// Purger deletes for good the organizations whose date has come: what modules keep
// elsewhere, the objects in the storage of the installation, the jobs, the data
// key, the rows, and last the organization with the accounts that belong to no
// other. purgeRun.steps has the order.
//
// What can forbid it is asked before anything goes (purgeRun.begin), and the legal
// holds again before each step. Every step can be repeated, so a purge that was cut
// off begins again at the first one. What stands in its way it writes to the log and to
// the audit log of the installation (purgeRun.hindered).
type Purger struct {
	pool   *pgxpool.Pool
	stores *Stores
	deps   PurgeDeps
	logger *slog.Logger

	holdsWait, hookTimeout, orgTurn time.Duration
}

// NewPurger returns a Purger.
func NewPurger(pool *pgxpool.Pool, stores *Stores, deps PurgeDeps, logger *slog.Logger) *Purger {
	return &Purger{pool: pool, stores: stores, deps: deps, logger: logger, holdsWait: holdsWait, hookTimeout: HookTimeout, orgTurn: orgTurn}
}

// Run works on every organization that is due, in an order that changes, while ctx
// leaves a whole turn. One that fails leaves the others alone. more: some of the work
// needs nothing but time, so Run should follow soon. The clock is that of the
// database, which set the dates.
func (p *Purger) Run(ctx context.Context) (more bool, err error) {
	orgs, err := p.due(ctx)
	if err != nil {
		return false, withoutRows(err)
	}
	for _, org := range orgs {
		if end, ok := ctx.Deadline(); ok && time.Until(end) < p.orgTurn {
			return true, nil
		}
		if p.purge(ctx, org) {
			more = true
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
	return more, nil
}

func (p *Purger) due(ctx context.Context) (orgs []uuid.UUID, err error) {
	err = p.system(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT id FROM organization WHERE state = 'pending_deletion' AND purge_after <= now() ORDER BY random()")
		if err != nil {
			return err
		}
		orgs, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		return err
	})
	return orgs, err
}

func (p *Purger) system(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return dbx.System(ctx, p.pool, dbx.ReasonPurge, fn)
}

// purgeRun is the work of one run on one organization.
type purgeRun struct {
	*Purger
	org    uuid.UUID
	name   string
	report purgeReport
	tables []string  // all that have rows of organizations
	now    time.Time // of the database, when the run locked the organization
	moved  bool      // this run deleted something
}

// steps are what a purge does, in this order. The modules come first, while the
// organization is still whole for them. The key goes before the rows: whatever
// remains anywhere from then on, sealed with it, is unreadable. The objects go twice: a
// chunk that was on its way comes after the first time, and none does once the rows
// are gone.
func (r *purgeRun) steps() []func(context.Context) error {
	return []func(context.Context) error{r.hooks, r.objects(false), r.jobs, r.key, r.rows, r.objects(true), r.last}
}

// purge takes org as far as it can. again: it needs nothing but another run.
func (p *Purger) purge(parent context.Context, org uuid.UUID) (again bool) {
	ctx, cancel := context.WithTimeout(parent, p.orgTurn)
	defer cancel()
	r := &purgeRun{Purger: p, org: org}
	err := r.begin(ctx)
	for _, step := range r.steps() {
		if err != nil {
			break
		}
		if err = r.notHeld(ctx, r.system); err != nil {
			break
		}
		err = errors.Join(step(ctx), r.save(ctx)) // also what a step did before it failed
	}
	switch {
	case err == nil, errors.Is(err, errNotDue), parent.Err() != nil:
		return false
	case isDeadlock(err), r.moved && (ctx.Err() != nil || errors.Is(err, recstore.ErrUnfinished)):
		p.logger.InfoContext(parent, "the purge of an organization goes on soon", "org_id", org, "err", withoutRows(err))
		return true
	}
	return r.hindered(parent, err)
}

// isDeadlock reports whether PostgreSQL ended the transaction for the sake of
// another one. It left no trace and can be repeated.
func isDeadlock(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "40P01"
}
