package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

var (
	errNoMailDelivery = fmt.Errorf("email delivery is not configured: %w", apperr.ErrFailedPrecondition)
	errEmailInUse     = fmt.Errorf("email already in use: %w", apperr.ErrAlreadyExists)
)

// limitEmailChange counts a request of userID for email: for the account and for the mailbox,
// before anything asks whether email is free, so that a refusal says nothing about it.
func (s *Service) limitEmailChange(ctx context.Context, userID uuid.UUID, email string) error {
	if err := s.limitHourly(ctx, "email_change:"+userID.String(), "too many changes of the email", EmailChanges); err != nil {
		return err
	}
	return s.limitLetter(ctx, lettersOpen, email)
}

// requestEmailChange mails to email a link that sets it as p's email
// (ConfirmEmailChange), or, when p cannot have email (emailFree), a letter that
// says so to its owner. p learns of no difference: both take the same steps, and
// the address waits for its link in the profile, which nobody gets for one that
// is taken. No letter names p. It voids p's older link. tx runs as
// werbot_system and holds p's user (lockPassword).
func (s *Service) requestEmailChange(ctx context.Context, tx pgx.Tx, p principal.Principal, email string) error {
	st := newStore(tx)
	free, err := emailFree(ctx, st, p.OrgID, email)
	if err != nil {
		return err
	}
	if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: p.UserID, Kind: tokenEmailChange}); err != nil {
		return err
	}
	raw, err := issueToken(ctx, st, tokenEmailChange, tokenClaims{UserID: &p.UserID, OrgID: &p.OrgID, Email: email})
	if err != nil {
		return err
	}
	if !free {
		return s.emails.EnqueueTx(ctx, tx, email, "email_taken", nil)
	}
	return s.emails.EnqueueTx(ctx, tx, email, "email_change", map[string]string{"url": s.cfg.WebURL + "/confirm-email/" + raw})
}

// CancelEmailChange voids the caller's waiting email change link of their organization, if
// there is one, whether or not the address could be used.
func (s *Service) CancelEmailChange(ctx context.Context) error {
	p, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	return s.profileTx(ctx, p, true, func(tx pgx.Tx) error {
		st := newStore(tx)
		if err := st.LockUser(ctx, p.UserID); err != nil { // a link that is being followed comes first
			return err
		}
		if _, err := st.GetPendingEmail(ctx, dbq.GetPendingEmailParams{UserID: p.UserID, OrgID: p.OrgID}); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: p.UserID, Kind: tokenEmailChange, OrgID: &p.OrgID}); err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "profile.update",
			IP: clientip.From(ctx), Data: map[string]any{"email_change_canceled": true}})
	})
}

// emailFree reports whether an account of orgID can take email: no user has it, and no other
// organization verified its domain, for accounts under that domain are that organization's to
// make (emailTrust.mayCreate). It asks both always, for the same work. tx of st runs as
// werbot_system.
func emailFree(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) (bool, error) {
	taken, err := st.EmailInUse(ctx, email)
	if err != nil {
		return false, err
	}
	t, err := trustEmail(ctx, st, orgID, email)
	return err == nil && !taken && t.mayCreate(), err
}

// checkNewEmail is errEmailInUse for an email that is not free (emailFree): one answer for
// both reasons, so it tells nobody which domains another organization verified.
func checkNewEmail(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) error {
	free, err := emailFree(ctx, st, orgID, email)
	if err == nil && !free {
		err = errEmailInUse
	}
	return err
}

// ConfirmEmailChange follows a link of requestEmailChange: it sets the new
// email, marks it proved and ends what the old one opened (endOldEmail), no
// session kept. The token alone authorizes, as a reset link does: whoever
// presents it, signed in or not, changes only the email of the user who asked
// for it. It runs as werbot_system and every statement is keyed by the
// token's user, who is locked before the token is spent (consumeToken); the
// address is checked again under that lock, and a refusal writes nothing and
// leaves the link unspent. The audit event goes to the organization the
// change was asked in; the link ends when the membership there is disabled.
func (s *Service) ConfirmEmailChange(ctx context.Context, token string) error {
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		st := newStore(tx)
		c, err := consumeToken(ctx, st, tokenEmailChange, token)
		if err != nil {
			return err
		}
		if c.UserID == nil || c.OrgID == nil {
			return errInvalidToken
		}
		m, err := st.GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: *c.OrgID, UserID: *c.UserID})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && m.Disabled {
			return errInvalidToken
		}
		if err != nil {
			return err
		}
		if err := checkNewEmail(ctx, st, *c.OrgID, c.Email); err != nil {
			return err
		}
		if err := st.SetUserEmail(ctx, dbq.SetUserEmailParams{ID: *c.UserID, Email: c.Email}); err != nil {
			return err
		}
		if err := s.endOldEmail(ctx, tx, principal.Principal{UserID: *c.UserID}); err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: c.OrgID, ActorUserID: c.UserID, ActorKind: "user", Action: "profile.update", IP: clientip.From(ctx),
			Data: map[string]any{"email_changed": true},
		})
	})
	if isUniqueViolation(err) { // another user took the address after the check
		return errEmailInUse
	}
	return err
}
