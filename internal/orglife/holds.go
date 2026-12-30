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

// moduleHolds has the legal holds that the Enterprise module worm keeps. The core reads
// only two other tables of a module, those of rotation, for a number that it prints
// (internal/system/awaiting.go), and moduleHolds only here. The rule is that a module
// answers for its own tables. But a hold outlives a move back to a build without that
// module, where nobody would answer, and a deletion cannot be undone. So the core looks
// for itself, and what it finds only ever forbids. werbot-ee tests this against the
// migrations of the module (TestLegalHoldsOfModule).
const moduleHolds = "ee_legal_hold"

// HeldByModule reports whether org has an active legal hold in moduleHolds, asked of the
// database and not of the module. Without the table there was never a module with holds,
// and nothing is held. A table that cannot be read as expected is an error.
func HeldByModule(ctx context.Context, tx pgx.Tx, org uuid.UUID) (held bool, err error) {
	err = readHolds(ctx, tx, func() error {
		return tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM public."+moduleHolds+" WHERE org_id = $1 AND released_at IS NULL)", org).Scan(&held)
	})
	return held, err
}

// HoldWindows returns the ranges of the active legal holds in moduleHolds, of every
// organization; none without the table. The errors are those of HeldByModule.
func HoldWindows(ctx context.Context, tx pgx.Tx) (windows []recordings.Window, err error) {
	err = readHolds(ctx, tx, func() (err error) {
		windows, err = activeWindows(ctx, tx)
		return err
	})
	return windows, err
}

// LockHoldWindows is HoldWindows for a deletion in tx that depends on them: whoever
// sets, changes or releases a hold waits until tx ends, in whatever build and also with
// plain SQL. It does not wait itself: while somebody does that, it is an error
// (lock_not_available).
func LockHoldWindows(ctx context.Context, tx pgx.Tx) (windows []recordings.Window, err error) {
	err = readHolds(ctx, tx, func() (err error) {
		if _, err := tx.Exec(ctx, lockModuleHolds); err != nil {
			return err
		}
		windows, err = activeWindows(ctx, tx)
		return err
	})
	return windows, err
}

const lockModuleHolds = "LOCK TABLE public." + moduleHolds + " IN SHARE MODE NOWAIT"

// HoldsOf returns what the active legal holds of org in moduleHolds are, in one value: it
// is another one when a hold was set, changed or released, and "" without a hold. Two
// holds with the same window can name other people, so the windows do not do. With lock it
// is as LockHoldWindows.
func HoldsOf(ctx context.Context, tx pgx.Tx, org uuid.UUID, lock bool) (holds string, err error) {
	err = readHolds(ctx, tx, func() error {
		if lock {
			if _, err := tx.Exec(ctx, lockModuleHolds); err != nil {
				return err
			}
		}
		return tx.QueryRow(ctx, "SELECT coalesce(encode(sha256(convert_to(string_agg(h::text, chr(10) ORDER BY h::text), 'UTF8')), 'hex'), '') FROM public."+moduleHolds+
			" h WHERE h.org_id = $1 AND h.released_at IS NULL", org).Scan(&holds)
	})
	return holds, err
}

func activeWindows(ctx context.Context, tx pgx.Tx) ([]recordings.Window, error) {
	rows, err := tx.Query(ctx, "SELECT org_id, from_ts, to_ts FROM public."+moduleHolds+" WHERE released_at IS NULL")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[recordings.Window])
}

// readHolds runs read when there is a table moduleHolds.
func readHolds(ctx context.Context, tx pgx.Tx, read func() error) error {
	var exists bool
	err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", "public."+moduleHolds).Scan(&exists)
	if err == nil && exists {
		err = read()
	}
	if err != nil {
		return fmt.Errorf("orglife: legal holds in the table public.%s: %w", moduleHolds, err)
	}
	return nil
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
