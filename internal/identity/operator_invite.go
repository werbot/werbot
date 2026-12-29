package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// The refusals of InviteOwnerByOperator, beside those of an invitation.
var (
	errOwnerSignsIn = fmt.Errorf("an owner of the organization can sign in and invites others: a password or an enabled identity provider is enough, "+
		"also while the provider does not answer: %w", apperr.ErrFailedPrecondition)
	errOwnerSignedIn = fmt.Errorf("an owner of the organization has an open session and can invite others: %w", apperr.ErrFailedPrecondition)
	errNoPassword    = fmt.Errorf("the account with this email has no password, so it cannot accept: invite an address without an account: %w", apperr.ErrFailedPrecondition)
)

// operatorName is the inviter in the letters that name no person.
const operatorName = "The operator of the server"

// Why no owner can sign in (OperatorInvite.Reason).
const (
	reasonNoOwner        = "no_owner"
	reasonOwnersDisabled = "owners_disabled"
	reasonNoSignIn       = "no_sign_in"
)

// OperatorInvite is an invitation that InviteOwnerByOperator sent: to own the organization
// OrgName, for Reason, of which Owners were told.
type OperatorInvite struct {
	OrgName, Reason string
	Owners          int
}

// InviteOwnerByOperator emails an invitation to own orgID from the operator of the server,
// who has no session. It is the way back into an organization that nobody can manage, and
// works only then: no active owner can sign in (orgstate.OwnerSignsIn) or has an open
// session, and the organization is active; its plan may be frozen. When it cannot tell, it
// refuses. The owners stay as they are, a disabled one too. Each of them gets an email in
// the same transaction, and their audit log has member.invite by the system with the reason.
//
// Lock order: the organization, its queues, the owners (queue.go).
func (s *Service) InviteOwnerByOperator(ctx context.Context, orgID uuid.UUID, email string) (out OperatorInvite, err error) {
	if !s.cfg.MailDelivery {
		return out, errNoMailDelivery
	}
	if err := s.learnPlans(ctx, orgID, uuid.Nil); err != nil {
		return out, err
	}
	in := invitation{orgID: orgID, inviter: operatorName, email: normalizeEmail(email), role: principal.RoleOwner}
	err = s.ChangingMembers(ctx, orgID, func(ctx context.Context) error {
		return dbx.System(ctx, s.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
			owners, err := s.lockedOut(ctx, tx, orgID)
			if err != nil {
				return err
			}
			if err := checkCanAccept(ctx, newStore(tx), in.email); err != nil {
				return err
			}
			if in.orgName, err = newStore(tx).GetOrgName(ctx, orgID); err != nil {
				return err
			}
			if err := s.emailInvite(ctx, tx, in); err != nil {
				return err
			}
			out = OperatorInvite{OrgName: in.orgName, Reason: whyLockedOut(owners), Owners: len(owners)}
			return s.tellOwners(ctx, tx, in, out.Reason, owners)
		})
	})
	return out, err
}

// InviteOwnerAsOperator is InviteOwner that names no caller: the letter comes from the
// operator of the server, and member.invite in orgID is by the system.
func (s *Service) InviteOwnerAsOperator(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, email string) error {
	name, err := newStore(tx).GetOrgName(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errOrgNotFound
	}
	if err != nil {
		return err
	}
	in := invitation{orgID: orgID, orgName: name, inviter: operatorName, email: normalizeEmail(email), role: principal.RoleOwner}
	if err := s.emailInvite(ctx, tx, in); err != nil {
		return err
	}
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "system", Action: "member.invite",
		Data: map[string]any{"email": in.email, "role": in.role}})
}

// lockedOut returns the owners of orgID, whom it locks, when none of them can manage it.
func (s *Service) lockedOut(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]dbq.ListOwnersRow, error) {
	if err := orgstate.RequireActive(ctx, tx, orgID); err != nil {
		return nil, err
	}
	st := newStore(tx)
	if _, err := lockOwners(ctx, st, orgID, uuid.Nil); err != nil {
		return nil, err
	}
	if signsIn, err := s.ownerSignsIn(ctx, tx, orgID, lostSignIn{}); err != nil {
		return nil, fmt.Errorf("cannot tell whether an owner can sign in: %w", err)
	} else if signsIn {
		return nil, errOwnerSignsIn
	}
	if open, err := st.OwnerHasSession(ctx, orgID); err != nil {
		return nil, err
	} else if open {
		return nil, errOwnerSignedIn
	}
	return st.ListOwners(ctx, orgID)
}

// checkCanAccept is errNoPassword for the email of an account without a password: nobody
// can prove it to AcceptInvite. Who has no account sets a password there, with which an
// owner signs in also under sso_enforced.
func checkCanAccept(ctx context.Context, st *dbq.Queries, email string) error {
	u, err := st.GetLoginUser(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil && u.PasswordHash == "" {
		err = errNoPassword
	}
	return err
}

// whyLockedOut is the reason why none of owners can sign in.
func whyLockedOut(owners []dbq.ListOwnersRow) string {
	switch {
	case len(owners) == 0:
		return reasonNoOwner
	case slices.ContainsFunc(owners, func(o dbq.ListOwnersRow) bool { return !o.Disabled }):
		return reasonNoSignIn
	}
	return reasonOwnersDisabled
}

// tellOwners emails owners who was invited by the operator and when, and writes the event.
func (s *Service) tellOwners(ctx context.Context, tx pgx.Tx, in invitation, reason string, owners []dbq.ListOwnersRow) error {
	data := map[string]string{"org": in.orgName, "email": in.email, "reason": reason, "at": time.Now().UTC().Format("2006-01-02 15:04 UTC")}
	for _, o := range owners {
		if err := s.emails.EnqueueTx(ctx, tx, o.Email, "owner_invited", data); err != nil {
			return err
		}
	}
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &in.orgID, ActorKind: "system", Action: "member.invite",
		Data: map[string]any{"email": in.email, "role": in.role, "reason": reason, "via": "werbot-server"}})
}
