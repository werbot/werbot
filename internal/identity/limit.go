package identity

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// The people limit of the organization's plan (active_humans). Every way into
// an organization checks it: an invitation (InviteMember) and its acceptance,
// the first login through an identity provider, Provision and a reactivation.
// Setup, CreateOrganization and InviteOwner do not, since an organization
// without an owner is of no use to anybody. Nothing else asks: who is a member
// signs in and works, whatever the limit.
//
// The check takes a lock on the organization's limit until the transaction
// ends. Lock order: the user who joins, if there is one, then the limit, then
// a new user, the owners and the membership. A way that goes against it can
// deadlock with another one. Deprovision and RevokeSessions lock the owners and
// the membership without the limit, so a transaction that also calls Provision
// or Reactivate calls these first.

// checkJoin refuses userID (uuid.Nil: a user not created yet) as a new member
// of orgID when the plan has no place left. A member, also a disabled one,
// takes no new place and passes, but for one whose removal is not finished (ErrRemoving).
func checkJoin(ctx context.Context, tx pgx.Tx, org limits.Org, orgID, userID uuid.UUID) error {
	m, err := newStore(tx).GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: orgID, UserID: userID})
	if err == nil {
		return removing(m)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return org.CheckSubject(ctx, tx, sdk.LimitActiveHumans, userID)
}

// checkInvited is checkJoin for the invitation c, which also lets the first
// owner in. The lock of the refused check is held, so of two invited owners
// only one is the first.
func checkInvited(ctx context.Context, tx pgx.Tx, org limits.Org, userID uuid.UUID, c tokenClaims) error {
	full := checkJoin(ctx, tx, org, *c.OrgID, userID)
	if !errors.Is(full, sdk.ErrLimitReached) || c.Role != principal.RoleOwner {
		return full
	}
	owners, err := lockOwners(ctx, newStore(tx), *c.OrgID, userID)
	if err != nil || len(owners) == 0 {
		return err
	}
	return full
}
