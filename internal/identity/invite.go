package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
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

// InviteMember emails an invitation to join the caller's organization with role.
func (s *Service) InviteMember(ctx context.Context, email, role string) error {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return err
	}
	if err := checkRole(p, role); err != nil {
		return err
	}
	email = normalizeEmail(email)
	return dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		inviter, err := newStore(tx).GetSessionInfo(ctx, dbq.GetSessionInfoParams{OrgID: p.OrgID, UserID: p.UserID})
		if err != nil {
			return err
		}
		return s.sendInvite(ctx, tx, invitation{orgID: p.OrgID, inviterID: p.UserID,
			orgName: inviter.OrgName, inviter: inviter.Name, email: email, role: role})
	})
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

// sendInvite issues the invite token of in, emails it and audits member.invite
// in the organization; a member's email is ErrAlreadyExists.
func (s *Service) sendInvite(ctx context.Context, tx pgx.Tx, in invitation) error {
	st := newStore(tx)
	switch member, err := st.IsMemberEmail(ctx, dbq.IsMemberEmailParams{OrgID: in.orgID, Email: in.email}); {
	case err != nil:
		return err
	case member:
		return fmt.Errorf("already a member: %w", apperr.ErrAlreadyExists)
	}
	raw, err := issueToken(ctx, st, tokenInvite, tokenClaims{OrgID: &in.orgID, Email: in.email, Role: in.role})
	if err != nil {
		return err
	}
	data := map[string]string{"url": s.cfg.WebURL + "/invite/" + raw, "org": in.orgName, "inviter": in.inviter}
	if err := s.emails.EnqueueTx(ctx, tx, in.email, "invite", data); err != nil {
		return err
	}
	return writeMemberAudit(ctx, tx, "member.invite", in.orgID, in.inviterID, uuid.Nil, map[string]any{"email": in.email, "role": in.role})
}

// AcceptInvite joins the invited organization. A signed-in user must own the
// invited email and keeps the session (token ""); an existing user confirms
// with the password, a new one is created from Login, Name and Password;
// each way verifies the invited email. Both get a session in the organization,
// unless the user has a second factor or the organization lets the invited role
// sign in only through its identity provider: then token is "" and the user
// signs in through the login page. Any failure leaves the token unspent.
func (s *Service) AcceptInvite(ctx context.Context, in AcceptInput, userAgent string) (string, error) {
	p, signedIn := principal.From(ctx)
	var token string
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		st := newStore(tx)
		c, err := consumeToken(ctx, st, tokenInvite, in.Token)
		if err != nil {
			return err
		}
		if c.OrgID == nil {
			return errInvalidToken
		}
		userID := p.UserID
		if signedIn {
			u, err := st.GetProfile(ctx, p.UserID)
			if err != nil {
				return err
			}
			if u.Email != c.Email {
				return fmt.Errorf("invite is for another email: %w", apperr.ErrPermissionDenied)
			}
		} else if userID, err = s.inviteeUser(ctx, st, c.Email, in); err != nil {
			return err
		}
		if err := joinInvited(ctx, tx, st, userID, c); err != nil {
			return err
		}
		if !signedIn {
			if token, err = s.inviteSession(ctx, st, userID, c, userAgent); err != nil {
				return err
			}
		}
		return writeMemberAudit(ctx, tx, "member.accept", *c.OrgID, userID, userID, nil)
	})
	return token, err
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

// inviteeUser returns the user with email, locked, after checking in.Password
// (a user without a password never passes), or creates one from in when no user
// has that email.
func (s *Service) inviteeUser(ctx context.Context, st *dbq.Queries, email string, in AcceptInput) (uuid.UUID, error) {
	u, err := st.GetLoginUser(ctx, email)
	if err == nil {
		if err := inviteePassword(ctx, u.PasswordHash, in.Password); err != nil {
			return uuid.Nil, err
		}
		return u.ID, lockPassword(ctx, st, u.ID, credentials{Email: email, PasswordHash: u.PasswordHash}, errInvalidCredentials)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}
	if in.Name == "" {
		return uuid.Nil, fmt.Errorf("name is required: %w", apperr.ErrInvalidArgument)
	}
	if err := validateLogin(in.Login); err != nil {
		return uuid.Nil, err
	}
	if err := validatePassword(in.Password); err != nil {
		return uuid.Nil, err
	}
	hash, err := hashPassword(ctx, in.Password)
	if err != nil {
		return uuid.Nil, err
	}
	id, err := st.CreateUser(ctx, dbq.CreateUserParams{Email: email, Login: in.Login, Name: in.Name, PasswordHash: hash})
	if isUniqueViolation(err) {
		return uuid.Nil, fmt.Errorf("login already taken: %w", apperr.ErrAlreadyExists)
	}
	return id, err
}
