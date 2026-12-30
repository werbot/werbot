package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// An admin of an MSP invites the first owner of a child organization with InviteOwner, or
// again with ReinviteOwner. Both leave out what InviteMember checks, so AllowOwnerInvite
// comes first.

// errHasMembers refuses another invitation from outside: the members invite others.
var errHasMembers = fmt.Errorf("organization already has members: %w", apperr.ErrFailedPrecondition)

// AllowOwnerInvite counts an invitation to own a child organization, sent to email by the
// caller, an owner or admin of the parent, and refuses it past the limits of the parent and
// of the mailbox (limitInvite), as InviteMember does; before that a bad address and a name
// of the caller that may not be shown. Ask it last (after CheckReinvite, when it is not the
// first invitation), before the transaction that sends the letter, and go on without the
// cancellation of ctx: a caller who hangs up must not use up a letter that does not go out.
// That the organization is a child is the check of the caller.
func (s *Service) AllowOwnerInvite(ctx context.Context, email string) error {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return err
	}
	email = normalizeEmail(email)
	if err := checkEmail(email); err != nil {
		return err
	}
	var inviter string
	if err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		info, err := newStore(tx).GetSessionInfo(ctx, dbq.GetSessionInfoParams{OrgID: p.OrgID, UserID: p.UserID})
		inviter = info.Name
		if errors.Is(err, pgx.ErrNoRows) { // the caller has left the parent meanwhile
			err = apperr.ErrPermissionDenied
		}
		return err
	}); err != nil {
		return err
	}
	if err := s.checkShownNames("", inviter); err != nil { // that of the child is new: checkName
		return err
	}
	ctx = context.WithoutCancel(ctx)
	return s.limitInvite(ctx, p.OrgID, s.cfg.PlanLimits.For(ctx, p.OrgID), email)
}

// CheckReinvite refuses an organization that ReinviteOwner refuses: one that is not active or
// has a member (errHasMembers). It locks the organization until tx ends. Ask it before
// AllowOwnerInvite too, in a transaction of its own: a refusal after the count takes a
// letter from the mailbox, on a cloud from every organization that invites it, and no letter
// and no event tells of it.
func (s *Service) CheckReinvite(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	if err := orgstate.LockNotDeleted(ctx, tx, orgID); err != nil {
		return err
	}
	if err := orgstate.RequireActive(ctx, tx, orgID); err != nil { // nobody can accept in a suspended one
		return err
	}
	has, err := newStore(tx).HasMembers(ctx, orgID)
	if err == nil && has {
		err = errHasMembers
	}
	return err
}

// ReinviteOwner is InviteOwner for an active organization that has no member yet; its open
// owner invitations end: their links answer as unknown ones. errHasMembers: somebody has
// accepted. It locks the organization until tx ends, so of two calls the second one ends the
// link of the first, and AcceptInvite, which locks the token first and the organization
// last, comes before it or finds no token. While somebody is accepting it does not wait but
// fails with an error for apperr.Busy, and tx is good for a rollback only. The caller has no
// lock on a row of the organization yet.
func (s *Service) ReinviteOwner(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, email string) error {
	if err := s.CheckReinvite(ctx, tx, orgID); err != nil {
		return err
	}
	if err := newStore(tx).DeleteOwnerInvites(ctx, orgID); err != nil {
		return err
	}
	return s.InviteOwner(ctx, tx, orgID, email)
}
