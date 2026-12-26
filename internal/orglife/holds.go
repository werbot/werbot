package orglife

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk/recordings"
)

// moduleHolds has the legal holds that the Enterprise module worm keeps. It is the only
// table of a module that the core reads, and only here. The rule is that a module
// answers for its own tables. But a hold outlives a move back to a build without that
// module, where nobody would answer, and a deletion cannot be undone. So the core looks
// for itself, and what it finds only ever forbids. werbot-ee tests this against the
// migrations of the module (TestLegalHoldsOfModule).
const moduleHolds = "ee_legal_hold"

// HeldByModule reports whether org has an active legal hold in moduleHolds, asked of the
// database and not of the module. Without the table there was never a module with holds,
// and nothing is held. A table that cannot be read as expected is an error.
func HeldByModule(ctx context.Context, tx pgx.Tx, org uuid.UUID) (held bool, err error) {
	var exists bool
	err = tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", "public."+moduleHolds).Scan(&exists)
	if err == nil && exists {
		err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM public."+moduleHolds+" WHERE org_id = $1 AND released_at IS NULL)", org).Scan(&held)
	}
	if err != nil {
		return false, fmt.Errorf("orglife: legal holds in the table public.%s: %w", moduleHolds, err)
	}
	return held, nil
}

// inSystem runs fn in a transaction of the system.
type inSystem func(ctx context.Context, fn func(pgx.Tx) error) error

// in is inSystem for whoever is in tx already: a second connection may not come while
// others wait for the locks of tx and have the rest of the pool.
func in(tx pgx.Tx) inSystem {
	return func(_ context.Context, fn func(pgx.Tx) error) error { return fn(tx) }
}

// heldNow reports whether org has an active legal hold: in the database (HeldByModule,
// in a transaction of system) or by the answer of a module, holds. Each of the two is
// enough. Both together may take wait. A window without an organization holds every one.
// With an error it is true.
func heldNow(ctx context.Context, system inSystem, holds func(context.Context) ([]recordings.Window, error),
	wait time.Duration, org uuid.UUID) (held bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	err = system(ctx, func(tx pgx.Tx) (err error) {
		held, err = HeldByModule(ctx, tx, org)
		return err
	})
	if held || err != nil {
		return true, err
	}
	windows, err := holds(ctx)
	if err != nil {
		return true, err
	}
	return slices.ContainsFunc(windows, func(w recordings.Window) bool { return w.OrgID == org || w.OrgID == uuid.Nil }), nil
}
