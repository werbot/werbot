package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// adminWait bounds each wait for a lock in RemoveInstanceAdmin. It is longer than a decision
// about support access takes (supportaccess.decideWait) and than one try of a sign-in
// (orgstate.SignIn): those that came first are done by then. The installation is locked no longer than this while others have the account.
const adminWait = "2500ms"

var errNoInstanceAdmin = fmt.Errorf("instance admin not found: %w", apperr.ErrNotFound)

// RemoveInstanceAdmin takes the right of an instance admin from userID for the instance
// admin by, who can be the same person, and returns the email of userID. The memberships
// and sessions of userID stay; the support access ends at the commit
// (support_access_over).
//
// The right of by is read under the lock of the installation: of two admins who take it
// from each other the second one has lost it by then and is refused (orgstate.RequireAdmin).
// Somebody who can manage the installation always stays (ensureAdminRemains). tx runs as
// werbot_system and holds no lock yet: the queue of userID comes first
// (orgstate.QueueRemoval), then the installation, then the account. No wait is longer than
// adminWait, for others need the installation too. After an error tx is good for a rollback
// only, and another one can try again (dbx.Again).
func (s *Service) RemoveInstanceAdmin(ctx context.Context, tx pgx.Tx, by, userID uuid.UUID) (email string, err error) {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+adminWait+"'"); err != nil {
		return "", err
	}
	if err := orgstate.QueueRemoval(ctx, tx, userID); err != nil {
		return "", err
	}
	if err := orgstate.LockInstallation(ctx, tx); err != nil {
		return "", err
	}
	if err := orgstate.RequireAdmin(ctx, tx, by); err != nil {
		return "", err
	}
	email, err = newStore(tx).RemoveInstanceAdmin(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNoInstanceAdmin
	}
	if err != nil {
		return "", err
	}
	return email, ensureAdminRemains(ctx, tx, userID)
}
