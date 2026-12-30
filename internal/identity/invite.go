package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// Invite is a pending invitation: not accepted and not expired.
type Invite struct {
	Email, Role string
	ExpiresAt   time.Time
}

// AcceptInput accepts an invite; Login and Name are needed only for a new
// user, Password for anyone without a session.
type AcceptInput struct {
	Token, Login, Name, Password string
}

// InviteMember emails an invitation to join the caller's organization with
// role, if the plan has a place left, email is no member's and the names in it may be shown
// (inviteNames). The invitation takes none: AcceptInvite checks again. Past the
// limits of the organization and of the mailbox (limitInvite), which count last,
// it returns apperr.ErrResourceExhausted.
func (s *Service) InviteMember(ctx context.Context, email, role string) error {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return err
	}
	if err := checkRole(p, role); err != nil {
		return err
	}
	email = normalizeEmail(email)
	org := s.cfg.PlanLimits.For(ctx, p.OrgID)
	in := invitation{orgID: p.OrgID, inviterID: p.UserID, email: email, role: role}
	if in.orgName, in.inviter, err = s.inviteNames(ctx, p, org, email); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx) // a caller who hangs up must not use up a letter that does not go out
	if err := s.limitInvite(ctx, p.OrgID, org, email); err != nil {
		return err
	}
	return dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error { return s.sendInvite(ctx, tx, in) })
}

// InviteOwner emails an invitation to own orgID from the caller, who need not
// be a member of it, and audits it in orgID. tx runs as werbot_system; whether
// the caller may do so is the check of the calling use case.
func (s *Service) InviteOwner(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, email string) error {
	p, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	names, err := newStore(tx).GetInviteNames(ctx, dbq.GetInviteNamesParams{OrgID: orgID, UserID: p.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errOrgNotFound
	}
	if err != nil {
		return err
	}
	return s.sendInvite(ctx, tx, invitation{orgID: orgID, inviterID: p.UserID,
		orgName: names.OrgName, inviter: names.Inviter, email: normalizeEmail(email), role: principal.RoleOwner})
}

// invitation is what sendInvite sends; email is normalized.
type invitation struct {
	orgID, inviterID              uuid.UUID
	orgName, inviter, email, role string
}

// sendInvite is emailInvite that audits member.invite by the inviter in the organization.
func (s *Service) sendInvite(ctx context.Context, tx pgx.Tx, in invitation) error {
	if err := s.emailInvite(ctx, tx, in); err != nil {
		return err
	}
	return writeMemberAudit(ctx, tx, "member.invite", in.orgID, in.inviterID, uuid.Nil, map[string]any{"email": in.email, "role": in.role})
}

// emailInvite issues the invite token of in and emails it; a member's email is
// ErrAlreadyExists.
func (s *Service) emailInvite(ctx context.Context, tx pgx.Tx, in invitation) error {
	st := newStore(tx)
	if err := refuseMember(ctx, st, in.orgID, in.email); err != nil {
		return err
	}
	raw, err := issueToken(ctx, st, tokenInvite, tokenClaims{OrgID: &in.orgID, Email: in.email, Role: in.role})
	if err != nil {
		return err
	}
	data := map[string]string{"url": s.cfg.WebURL + "/invite/" + raw, "org": in.orgName, "inviter": in.inviter}
	return s.emails.EnqueueTx(ctx, tx, in.email, "invite", data)
}

// refuseMember is ErrAlreadyExists when email is that of a member of orgID.
func refuseMember(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) error {
	member, err := st.IsMemberEmail(ctx, dbq.IsMemberEmailParams{OrgID: orgID, Email: email})
	if err == nil && member {
		err = fmt.Errorf("already a member: %w", apperr.ErrAlreadyExists)
	}
	return err
}

// AcceptInvite joins the invited organization. A signed-in user must own the
// invited email and keeps the session (token ""); an existing user confirms
// with the password, a new one is created from Login, Name and Password;
// each way verifies the invited email. Both get a session in the organization,
// unless the user has a second factor or the organization lets the invited role
// sign in only through its identity provider: then token is "" and the user
// signs in through the login page. An organization that is not active takes
// nobody (orgstate.RequireActive), and a plan without a place left refuses a new
// member (limits.LimitError). Any failure leaves the token unspent.
func (s *Service) AcceptInvite(ctx context.Context, in AcceptInput, userAgent string) (string, error) {
	orgID, err := s.inviteOrg(ctx, in.Token)
	if err != nil {
		return "", err
	}
	if err := s.learnPlans(ctx, orgID, uuid.Nil); err != nil { // for checkPlace
		return "", err
	}
	org := s.cfg.PlanLimits.For(ctx, orgID)
	var token string
	err = dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		st := newStore(tx)
		c, err := consumeToken(ctx, st, tokenInvite, in.Token)
		if err != nil {
			return err
		}
		if c.OrgID == nil || *c.OrgID != orgID { // org has the limits of orgID
			return errInvalidToken
		}
		userID, err := s.joinInvitee(ctx, tx, org, c, in)
		if err != nil {
			return err
		}
		if _, signedIn := principal.From(ctx); !signedIn {
			if token, err = s.inviteSession(ctx, st, userID, c, userAgent); err != nil {
				return err
			}
		}
		return writeMemberAudit(ctx, tx, "member.accept", *c.OrgID, userID, userID, nil)
	})
	return token, err
}

// inviteOrg is the organization of a live invite token, read before the
// transaction that accepts it: the plan is asked for in between.
func (s *Service) inviteOrg(ctx context.Context, raw string) (uuid.UUID, error) {
	var orgID *uuid.UUID
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		orgID, err = newStore(tx).GetTokenOrg(ctx, dbq.GetTokenOrgParams{TokenHash: hashSecret(raw), Kind: tokenInvite})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && orgID == nil {
		return uuid.Nil, errInvalidToken
	}
	if err != nil {
		return uuid.Nil, err
	}
	return *orgID, nil
}

// joinInvitee makes the invitee of c a member and returns the user, who is
// created only after the limit check. The organization, which must be active, is
// asked last: user, limit, membership, organization. A refusal undoes the rest.
func (s *Service) joinInvitee(ctx context.Context, tx pgx.Tx, org limits.Org, c tokenClaims, in AcceptInput) (uuid.UUID, error) {
	st := newStore(tx)
	userID, create, err := s.invitee(ctx, st, c.Email, in)
	if err != nil {
		return uuid.Nil, err
	}
	if err := s.checkPlace(ctx, tx, org, userID, c); err != nil {
		return uuid.Nil, err
	}
	if create != nil {
		if userID, err = st.CreateUser(ctx, *create); isUniqueViolation(err) {
			return uuid.Nil, fmt.Errorf("login already taken: %w", apperr.ErrAlreadyExists)
		} else if err != nil {
			return uuid.Nil, err
		}
	}
	if err := joinInvited(ctx, tx, st, userID, c); err != nil {
		return uuid.Nil, err
	}
	return userID, orgstate.RequireActive(ctx, tx, *c.OrgID)
}

// checkPlace is checkInvited that also lets an owner in when no owner can sign in
// (InviteOwnerByOperator), as it lets the first one in: the locks of the refused check are
// held, so of two of them only one passes.
func (s *Service) checkPlace(ctx context.Context, tx pgx.Tx, org limits.Org, userID uuid.UUID, c tokenClaims) error {
	full := checkInvited(ctx, tx, org, userID, c)
	if !errors.Is(full, sdk.ErrLimitReached) || c.Role != principal.RoleOwner {
		return full
	}
	if signsIn, err := s.ownerSignsIn(ctx, tx, *c.OrgID, lostSignIn{}); err != nil || !signsIn {
		return err
	}
	return full
}

// inviteSession opens the session of an invitee who is not signed in; a user
// with a second factor, or one who must use the identity provider of the
// organization, gets none ("").
func (s *Service) inviteSession(ctx context.Context, st *dbq.Queries, userID uuid.UUID, c tokenClaims, userAgent string) (string, error) {
	if sso, err := ssoRequired(ctx, st, *c.OrgID, c.Role); err != nil || sso {
		return "", err
	}
	has, err := st.HasFactor(ctx, userID)
	if err != nil || has {
		return "", err
	}
	return s.createSession(ctx, st, userID, *c.OrgID, false, userAgent)
}

// invitee returns the user with the invited email, locked: the signed-in
// caller, or whoever in.Password proves (a user without a password never
// passes). When no user has that email it returns the one to create from in.
func (s *Service) invitee(ctx context.Context, st *dbq.Queries, email string, in AcceptInput) (uuid.UUID, *dbq.CreateUserParams, error) {
	if p, signedIn := principal.From(ctx); signedIn {
		return p.UserID, nil, lockSignedInInvitee(ctx, st, p.UserID, email)
	}
	u, err := st.GetLoginUser(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		create, err := s.newInvitee(ctx, email, in)
		return uuid.Nil, create, err
	}
	if err != nil {
		return uuid.Nil, nil, err
	}
	if err := inviteePassword(ctx, u.PasswordHash, in.Password); err != nil {
		return uuid.Nil, nil, err
	}
	return u.ID, nil, lockPassword(ctx, st, u.ID, credentials{Email: email, PasswordHash: u.PasswordHash}, errInvalidCredentials)
}

// lockSignedInInvitee locks userID, who must own the invited email: the lock
// comes first, so that the email cannot change after it is compared.
func lockSignedInInvitee(ctx context.Context, st *dbq.Queries, userID uuid.UUID, email string) error {
	if err := st.LockUser(ctx, userID); err != nil {
		return err
	}
	u, err := st.GetProfile(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // deleted meanwhile: the foreign key of the membership refuses it
	}
	if err == nil && u.Email != email {
		err = fmt.Errorf("invite is for another email: %w", apperr.ErrPermissionDenied)
	}
	return err
}

// newInvitee is the user in describes, validated, with email.
func (s *Service) newInvitee(ctx context.Context, email string, in AcceptInput) (*dbq.CreateUserParams, error) {
	if err := s.checkName("name", in.Name); err != nil {
		return nil, err
	}
	if err := validateLogin(in.Login); err != nil {
		return nil, err
	}
	if err := validatePassword(in.Password); err != nil {
		return nil, err
	}
	hash, err := hashPassword(ctx, in.Password)
	if err != nil {
		return nil, err
	}
	return &dbq.CreateUserParams{Email: email, Login: in.Login, Name: in.Name, PasswordHash: hash}, nil
}
