package identity

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// ensureDeletable fails with ErrFailedPrecondition when the account of userID
// must stay: it is the last instance admin or the only owner of an
// organization. The admins are locked before the memberships, as an accepted
// invitation changes the user row before it inserts the membership. An
// external login (linkExternal) inserts the link, which refers to both, before
// it changes the user row: it can deadlock with a deletion, and PostgreSQL
// then rolls one of the two back.
func ensureDeletable(ctx context.Context, st *dbq.Queries, userID uuid.UUID) error {
	if err := ensureNotLastInstanceAdmin(ctx, st, userID); err != nil {
		return err
	}
	return ensureNotSoleOwner(ctx, st, userID)
}

// ensureNotLastInstanceAdmin fails with ErrFailedPrecondition when userID is
// an instance admin and no other one can sign in. It locks the rows of the
// instance admins until the transaction ends, so two concurrent deletions
// cannot both remove the last ones; for any other user it locks nothing.
func ensureNotLastInstanceAdmin(ctx context.Context, st *dbq.Queries, userID uuid.UUID) error {
	admins, err := st.LockInstanceAdmins(ctx, userID)
	if err != nil {
		return err
	}
	remains := func(a dbq.LockInstanceAdminsRow) bool { return a.ID != userID && a.CanSignIn }
	if len(admins) > 0 && !slices.ContainsFunc(admins, remains) {
		return fmt.Errorf("last instance admin: %w", apperr.ErrFailedPrecondition)
	}
	return nil
}

// ensureNotLastOwner fails with ErrFailedPrecondition when userID is the only
// enabled owner of orgID (a disabled owner never counts as the remaining
// one). It locks the owner rows until the transaction ends, so two
// concurrent changes cannot both remove the last owners.
func ensureNotLastOwner(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID) error {
	owners, err := st.LockOrgOwners(ctx, orgID)
	if err != nil {
		return err
	}
	if len(owners) == 1 && slices.Contains(owners, userID) {
		return fmt.Errorf("last owner: %w", apperr.ErrFailedPrecondition)
	}
	return nil
}

// ensureNotSoleOwner fails with ErrFailedPrecondition when userID is the only
// enabled owner of any organization, so deleting the user cannot orphan one. It locks
// the owner rows of those organizations until the transaction ends.
func ensureNotSoleOwner(ctx context.Context, st *dbq.Queries, userID uuid.UUID) error {
	rows, err := st.LockUserOwnedOrgs(ctx, userID)
	if err != nil {
		return err
	}
	owners := map[uuid.UUID][]uuid.UUID{}
	for _, r := range rows {
		owners[r.OrgID] = append(owners[r.OrgID], r.UserID)
	}
	for _, ids := range owners {
		if len(ids) == 1 && ids[0] == userID {
			return fmt.Errorf("sole owner of an organization: %w", apperr.ErrFailedPrecondition)
		}
	}
	return nil
}
