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
// Lock order: the one in queue.go, with the installation in the deletion of an
// instance admin only, then agent, then the other rows of the user. A transaction
// that inserts a row referring to a user, or changes the user, after it locked a
// later row of that user locks the user first:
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
//   - the approval before the user who decides: a decision.
func ensureDeletable(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	st := newStore(tx)
	if err := ensureNotLastInstanceAdmin(ctx, tx, userID); err != nil {
		return err
	}
	if err := st.QueueForDeletion(ctx, userID); err != nil {
		return err
	}
	_, err := st.LockUserForDeletion(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return err
	}
	if err := st.LockOrgsDeletedBy(ctx, userID); err != nil {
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
	return ensureAdminRemains(ctx, tx, userID)
}

// ensureAdminRemains fails with ErrFailedPrecondition when nobody but userID can manage
// the installation. tx has orgstate.LockInstallation.
func ensureAdminRemains(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	remains, err := orgstate.AdminRemains(ctx, tx, userID, uuid.Nil)
	if err == nil && !remains {
		err = fmt.Errorf("last instance admin: another one must be able to manage the installation; that takes an enabled membership in an organization "+
			"that is not being deleted, and there a sign-in with a password or a verified email domain: %w", apperr.ErrFailedPrecondition)
	}
	return err
}

var errSecondOrganization = fmt.Errorf("with a second organization no instance admin could manage the installation: verify the email domain of your organization, "+
	"or make somebody an instance admin who signs in with a password: %w", apperr.ErrFailedPrecondition)

// managesAlone reports whether the installation has only one organization and somebody can
// manage it. A second one can take that away: a provider without a verified domain then
// opens only sessions that are bound to their organization (orgstate.Managers). A third one
// changes nothing, so only the creation of the second one locks the installation, until the
// transaction ends. The caller can have locks that come after this one: it does not wait.
func managesAlone(ctx context.Context, tx pgx.Tx) (bool, error) {
	var alone bool
	if err := tx.QueryRow(ctx, "SELECT count(*) = 1 FROM (SELECT FROM organization LIMIT 2) o").Scan(&alone); err != nil || !alone {
		return false, err
	}
	if _, err := tx.Exec(ctx, "SELECT FROM installation FOR UPDATE NOWAIT"); err != nil {
		return false, apperr.Busy(err)
	}
	return orgstate.AdminRemains(ctx, tx, uuid.Nil, uuid.Nil)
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
// enabled owner of any organization, so deleting the user cannot orphan one. It
// locks the owners of every organization of the user, as each change of a role
// does first, and then the memberships of the user: until the transaction ends
// nobody makes the user an owner, and an owner who remains stays one. The role is
// the one under these locks. A sign-in and a session start of those owners wait
// until then too.
func ensureNotSoleOwner(ctx context.Context, st *dbq.Queries, userID uuid.UUID) error {
	if err := st.QueueForMemberships(ctx, userID); err != nil {
		return err
	}
	owners, err := st.LockUserOrgOwners(ctx, userID)
	if err != nil {
		return err
	}
	memberships, err := st.LockUserMemberships(ctx, userID)
	if err != nil {
		return err
	}
	for _, m := range memberships {
		if m.Owner && !slices.ContainsFunc(owners, func(o dbq.LockUserOrgOwnersRow) bool { return o.OrgID == m.OrgID && o.UserID != userID }) {
			return fmt.Errorf("sole owner of an organization: %w", apperr.ErrFailedPrecondition)
		}
	}
	return nil
}
