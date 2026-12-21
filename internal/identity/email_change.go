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

// requestEmailChange mails to email a link that sets it as p's email
// (ConfirmEmailChange); name greets. It voids p's older link. tx runs as
// werbot_system and holds p's user (lockPassword).
func (s *Service) requestEmailChange(ctx context.Context, tx pgx.Tx, p principal.Principal, name, email string) error {
	st := newStore(tx)
	if err := checkNewEmail(ctx, st, p.OrgID, email); err != nil {
		return err
	}
	if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: p.UserID, Kind: tokenEmailChange}); err != nil {
		return err
	}
	raw, err := issueToken(ctx, st, tokenEmailChange, tokenClaims{UserID: &p.UserID, OrgID: &p.OrgID, Email: email})
	if err != nil {
		return err
	}
	return s.emails.EnqueueTx(ctx, tx, email, "email_change", map[string]string{"url": s.cfg.WebURL + "/confirm-email/" + raw, "name": name})
}

// checkNewEmail refuses email when a user has it, or when an organization
// other than orgID verified its domain: accounts under that domain are that
// organization's to make (emailTrust.mayCreate). Both answer errEmailInUse, as
// Provision does, so the answer tells nobody which domains another
// organization verified. tx of st runs as werbot_system.
func checkNewEmail(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, email string) error {
	taken, err := st.EmailInUse(ctx, email)
	if err != nil {
		return err
	}
	if taken {
		return errEmailInUse
	}
	t, err := trustEmail(ctx, st, orgID, email)
	if err == nil && !t.mayCreate() {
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
// change was asked in.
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

// PendingEmail returns the new email of the caller's waiting change link, ""
// for none. The link of another organization's session is not seen.
func (s *Service) PendingEmail(ctx context.Context) (string, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return "", err
	}
	var email string
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		email, err = newStore(tx).GetPendingEmail(ctx, p.UserID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
		return err
	})
	return email, err
}
