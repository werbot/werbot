// Package orgstate has the states of an organization (organization.state) and
// the refusals of one that is not active. internal/orglife changes the state.
package orgstate

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// The states of an organization.
const (
	Active          = "active"
	Suspended       = "suspended"        // an instance admin stopped it
	PendingDeletion = "pending_deletion" // its purge waits for organization.purge_after
)

// The refusals of an organization that is not active.
var (
	ErrSuspended       = fmt.Errorf("organization suspended: %w", apperr.ErrFailedPrecondition)
	ErrPendingDeletion = fmt.Errorf("organization pending deletion: %w", apperr.ErrFailedPrecondition)
	ErrPurging         = fmt.Errorf("organization is being purged: %w", apperr.ErrFailedPrecondition)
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
	case state == PendingDeletion:
		return ErrPendingDeletion
	}
	return fmt.Errorf("orgstate: unknown state %q", state)
}

// RequireActive is the refusal of orgID unless it is active, and
// apperr.ErrNotFound when tx sees no such organization. It locks the row until tx
// ends: a suspension or a deletion waits for tx and then sees what tx wrote, or tx
// waits and is refused. Call it before tx locks sessions, runs or other rows
// that a change of the state locks after the organization.
func RequireActive(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	var state string
	var purging bool
	err := tx.QueryRow(ctx, "SELECT state, purge_started_at IS NOT NULL FROM organization WHERE id = $1 FOR SHARE", orgID).Scan(&state, &purging)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("organization not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("orgstate: read the organization: %w", err)
	}
	return Check(state, purging)
}
