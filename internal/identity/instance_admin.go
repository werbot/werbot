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

// The refusals of RemoveInstanceAdmin, beside that of ensureAdminRemains.
var (
	errAdminNoMore     = fmt.Errorf("you are no longer an instance admin: %w", apperr.ErrPermissionDenied)
	errNoInstanceAdmin = fmt.Errorf("instance admin not found: %w", apperr.ErrNotFound)
)

// RemoveInstanceAdmin takes the right of an instance admin from userID for the instance
// admin by, who can be the same person, and returns the email of userID. The memberships
// and sessions of userID stay; the support access ends at the commit
// (support_access_over).
//
// The right of by is read under the lock of the installation: of two admins who take it
// from each other the second one has lost it by then and is refused (errAdminNoMore).
// Somebody who can manage the installation always stays (ensureAdminRemains). tx runs as
// werbot_system and holds no lock yet: the installation comes first, then the account.
// After an error it is good for a rollback only.
func (s *Service) RemoveInstanceAdmin(ctx context.Context, tx pgx.Tx, by, userID uuid.UUID) (email string, err error) {
	if err := orgstate.LockInstallation(ctx, tx); err != nil {
		return "", err
	}
	st := newStore(tx)
	admin, err := st.IsInstanceAdmin(ctx, by)
	if err != nil {
		return "", err
	}
	if !admin {
		return "", errAdminNoMore
	}
	email, err = st.RemoveInstanceAdmin(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNoInstanceAdmin
	}
	if err != nil {
		return "", err
	}
	return email, ensureAdminRemains(ctx, tx, userID)
}
