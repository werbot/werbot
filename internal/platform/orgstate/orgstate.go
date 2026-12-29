// Package orgstate has the states of an organization (organization.state) and
// the refusals of one that is not active. internal/orglife changes the state.
package orgstate

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// The states of an organization.
const (
	Active          = "active"
	Suspended       = "suspended"        // an instance admin stopped it
	Blocked         = "blocked"          // an instance admin stopped it and closed reading too
	PendingDeletion = "pending_deletion" // its purge waits for organization.purge_after
)

// The refusals of an organization that is not active, and ErrFrozen of an active
// one whose plan is frozen (sdk.PlanFrozen): its settings do not change.
var (
	ErrSuspended       = fmt.Errorf("organization suspended: %w", apperr.ErrFailedPrecondition)
	ErrBlocked         = fmt.Errorf("organization blocked: %w", apperr.ErrFailedPrecondition)
	ErrPendingDeletion = fmt.Errorf("organization pending deletion: %w", apperr.ErrFailedPrecondition)
	ErrPurging         = fmt.Errorf("organization is being purged: %w", apperr.ErrFailedPrecondition)
	ErrFrozen          = fmt.Errorf("organization frozen: %w", apperr.ErrFailedPrecondition)
)

// errBusy: a change of the organization holds its row longer than lockWait.
var errBusy error = busyError{fmt.Errorf("organization is being changed, try again later: %w", apperr.ErrUnavailable)}

// busyError keeps the SQLSTATE of the wait that was given up, for whoever tries again
// (apperr.IsBusy).
type busyError struct{ error }

func (e busyError) Unwrap() error  { return e.error }
func (busyError) SQLState() string { return lockNotAvailable }

const (
	// lockWait bounds the wait of requireActive, which keeps a connection of the
	// pool: a deletion that looks at the legal holds has the row for seconds.
	lockWait = "1s"
	// lockNotAvailable is SQLSTATE lock_not_available (lock_timeout).
	lockNotAvailable = "55P03"
)

// Check is nil for an active organization, else the refusal of its state;
// purging: organization.purge_started_at is set. An unknown state is an error.
func Check(state string, purging bool) error {
	switch {
	case purging:
		return ErrPurging
	case state == Active:
		return nil
	case state == Suspended:
		return ErrSuspended
	case state == Blocked:
		return ErrBlocked
	case state == PendingDeletion:
		return ErrPendingDeletion
	}
	return fmt.Errorf("orgstate: unknown state %q", state)
}

// RequireActive is the refusal of orgID unless it is active, and
// apperr.ErrNotFound when tx sees no such organization. It locks the row until tx
// ends: a suspension or a deletion waits for tx and then sees what tx wrote, or tx
// waits and is refused. After a second of waiting it is apperr.ErrUnavailable, and
// tx is good for a rollback only. Otherwise the lock_timeout of tx is as before.
// Call it before tx locks sessions, runs or other rows that a change of the state
// locks after the organization.
func RequireActive(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	return requireActive(ctx, tx, orgID, "SHARE")
}

// LockNotDeleted is RequireActive that lets a suspended organization pass too, as
// support access does, and locks the row for tx alone: of two transactions the second
// one waits, and a statement after this one sees what the first one wrote.
func LockNotDeleted(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	if err := requireActive(ctx, tx, orgID, "NO KEY UPDATE"); !errors.Is(err, ErrSuspended) {
		return err
	}
	return nil
}

// requireActive is RequireActive with the lock mode, a constant.
func requireActive(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, mode string) error {
	state, purging, err := lock(ctx, tx, orgID, mode)
	var pe *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("organization not found: %w", apperr.ErrNotFound)
	case errors.As(err, &pe) && pe.Code == lockNotAvailable:
		return errBusy
	case err != nil:
		return fmt.Errorf("orgstate: read the organization: %w", err)
	}
	return Check(state, purging)
}

// lock reads and locks the row of orgID in one round trip. werbot.lock_timeout
// keeps the lock_timeout of tx meanwhile.
func lock(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, mode string) (state string, purging bool, err error) {
	b := &pgx.Batch{}
	b.Queue("SELECT set_config('werbot.lock_timeout', current_setting('lock_timeout'), true)")
	b.Queue("SELECT set_config('lock_timeout', $1, true)", lockWait)
	b.Queue("SELECT state, purge_started_at IS NOT NULL FROM organization WHERE id = $1 FOR "+mode, orgID).
		QueryRow(func(row pgx.Row) error { return row.Scan(&state, &purging) })
	b.Queue("SELECT set_config('lock_timeout', current_setting('werbot.lock_timeout'), true)")
	err = tx.SendBatch(ctx, b).Close()
	return state, purging, err
}
