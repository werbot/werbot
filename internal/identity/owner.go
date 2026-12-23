package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// ensureDeletable fails with ErrFailedPrecondition when the account of userID
// must stay: it is the last instance admin or the only owner of an
// organization; ErrNotFound: the account is gone. It locks what the answer
// depends on until the transaction ends, so no membership of the user appears
// between the checks and the deletion.
//
// Lock order: installation (in the deletion of an instance admin), users,
// membership (the owners, then the member), agent, then the other rows of the
// user. A transaction that inserts a row referring to a user, or changes the
// user, after it locked a later row of that user locks the user first:
// lockLoginMember, lockMFALogin, consumeToken, externalUser, linkExternal,
// joinInvited, lockPassword, Provision, storePasskey and GenerateRecoveryCodes
// here, openSession and lockCaller in the oauth package, a session start and a
// break-glass request in internal/session and internal/access.
//
// How strong the lock on the user is:
//   - FOR UPDATE: the deletion;
//   - FOR NO KEY UPDATE (LockUser): whatever changes the user later, such as a
//     new password or email, a provider login or an accepted invitation;
//   - FOR SHARE: what opens a session or approves one (a password login, a switch,
//     the consent and exchange of a CLI login, a new agent profile). It and
//     a new password wait for each other, so whichever comes second sees what
//     the first did. Never change the user under it alone: two such
//     transactions deadlock;
//   - FOR KEY SHARE: a session start and a break-glass request, which wait for
//     the deletion only.
//
// Older paths lock a child row first, so a deletion of the same account can
// deadlock with them, and PostgreSQL rolls one of the two back. Among them:
//   - a factor, ceremony or challenge before membership: the confirmation of a TOTP
//     enrollment, a step-up, an MFA challenge;
//   - the approval before user and membership: a decision;
//   - the SCIM user before membership: a SCIM update or delete (Enterprise).
func ensureDeletable(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	st := newStore(tx)
	if err := ensureNotLastInstanceAdmin(ctx, tx, userID); err != nil {
		return err
	}
	_, err := st.LockUserForDeletion(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return err
	}
	return ensureNotSoleOwner(ctx, st, userID)
}

// ensureNotLastInstanceAdmin fails with ErrFailedPrecondition when userID is
// an instance admin and no other one can manage the installation
// (orgstate.AdminRemains). It locks the installation until the transaction ends,
// so two concurrent deletions, of an account or of an organization, cannot both
// remove the last ones; for any other user it locks nothing.
func ensureNotLastInstanceAdmin(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	admin, err := newStore(tx).IsInstanceAdmin(ctx, userID)
	if err != nil || !admin {
		return err
	}
	if err := orgstate.LockInstallation(ctx, tx); err != nil {
		return err
	}
	remains, err := orgstate.AdminRemains(ctx, tx, userID, uuid.Nil)
	if err == nil && !remains {
		err = fmt.Errorf("last instance admin: another one must be able to manage the installation; that takes an enabled membership in an organization "+
			"that is not being deleted, and there a sign-in with a password or a verified email domain: %w", apperr.ErrFailedPrecondition)
	}
	return err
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
