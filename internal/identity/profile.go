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
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// readProfile reads p's user with the new email of the change link asked for
// in p's organization: a link of another organization is not shown.
func readProfile(ctx context.Context, st *dbq.Queries, p principal.Principal) (User, error) {
	r, err := st.GetProfile(ctx, p.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, apperr.ErrUnauthenticated
	}
	if err != nil {
		return User{}, err
	}
	pending, err := st.GetPendingEmail(ctx, dbq.GetPendingEmailParams{UserID: p.UserID, OrgID: p.OrgID})
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return User{ID: r.ID, Email: r.Email, Login: r.Login, Name: r.Name, CreatedAt: r.CreatedAt, PendingEmail: pending}, err
}

// Profile returns the caller's user.
func (s *Service) Profile(ctx context.Context) (User, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return User{}, err
	}
	var u User
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		u, err = readProfile(ctx, newStore(tx), p)
		return err
	})
	return u, err
}

// UpdateProfile sets the caller's name. A new email needs the current
// password and mail delivery; it changes nothing on the user but mails a link
// to the new address (requestEmailChange), and only the link sets it
// (ConfirmEmailChange). The answer is the same when another user has the email.
// Past the limits of limitEmailChange it is apperr.ErrResourceExhausted.
func (s *Service) UpdateProfile(ctx context.Context, name, email, currentPassword string) (User, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return User{}, err
	}
	if err := s.checkName("name", name); err != nil {
		return User{}, err
	}
	newEmail, was, err := s.checkEmailChange(ctx, p, normalizeEmail(email), currentPassword)
	if err != nil {
		return User{}, err
	}
	if newEmail != nil {
		ctx = context.WithoutCancel(ctx) // as in InviteMember
		if err := s.limitEmailChange(ctx, p.UserID, *newEmail); err != nil {
			return User{}, err
		}
	}
	var u User
	err = s.profileTx(ctx, p, newEmail != nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		if newEmail != nil {
			if err := lockPassword(ctx, st, p.UserID, was, errWrongPassword); err != nil {
				return err
			}
		}
		if err := st.UpdateProfile(ctx, dbq.UpdateProfileParams{ID: p.UserID, Name: name}); err != nil {
			return err
		}
		var data map[string]any
		if newEmail != nil {
			if err := s.requestEmailChange(ctx, tx, p, *newEmail); err != nil {
				return err
			}
			data = map[string]any{"email_change_requested": true}
		}
		if u, err = readProfile(ctx, st, p); err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "profile.update", IP: clientip.From(ctx), Data: data,
		})
	})
	return u, err
}

// endOldEmail ends in tx what p's old email opened: every session but p's
// (CLI sessions: email_changed) and the open reset links.
func (s *Service) endOldEmail(ctx context.Context, tx pgx.Tx, p principal.Principal) error {
	st := newStore(tx)
	if err := st.DeleteOtherUserSessions(ctx, dbq.DeleteOtherUserSessionsParams{UserID: p.UserID, KeepID: p.SessionID}); err != nil {
		return err
	}
	if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: p.UserID, Kind: tokenPasswordReset}); err != nil {
		return err
	}
	return s.endOtherSignIns(ctx, tx, p.UserID, p.CLISessionID, "email_changed")
}

// profileTx runs fn, a profile update of p, in p's organization; a new email
// is checked against every user and the domains of every organization, so it
// runs as werbot_system and every statement of fn is keyed by p's user.
func (s *Service) profileTx(ctx context.Context, p principal.Principal, newEmail bool, fn func(pgx.Tx) error) error {
	if newEmail {
		return dbx.System(ctx, s.pool, dbx.ReasonSession, fn)
	}
	return dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, fn)
}

// checkEmailChange returns &email when it differs from the caller's email,
// mail can reach it and password is the current one, or nil when the email
// stays. was are the credentials it compared with.
func (s *Service) checkEmailChange(ctx context.Context, p principal.Principal, email, password string) (newEmail *string, was credentials, err error) {
	was, err = s.credentials(ctx, p)
	if err != nil || was.Email == email {
		return nil, was, err
	}
	if !s.cfg.MailDelivery {
		return nil, was, errNoMailDelivery
	}
	return &email, was, checkCurrentPassword(ctx, was.PasswordHash, password)
}

// credentials reads those of p. The caller checks the password outside any
// transaction (argon2 holds no connection), and the transaction that relies on
// the answer calls lockPassword.
func (s *Service) credentials(ctx context.Context, p principal.Principal) (c credentials, err error) {
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		c, err = newStore(tx).GetCredentials(ctx, p.UserID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = apperr.ErrUnauthenticated
	}
	return c, err
}

// ChangePassword sets a new password after checking the current one and
// signs the user out everywhere except the current session: other cookie
// sessions end and CLI sessions are revoked (password_reset) in every
// organization of the user, so the transaction runs as werbot_system and
// every statement is keyed by the caller's user.
func (s *Service) ChangePassword(ctx context.Context, current, next string) error {
	p, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	if err := validatePassword(next); err != nil {
		return err
	}
	was, err := s.credentials(ctx, p)
	if err != nil {
		return err
	}
	if err := checkCurrentPassword(ctx, was.PasswordHash, current); err != nil {
		return err
	}
	hash, err := hashPassword(ctx, next)
	if err != nil {
		return err
	}
	return dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
		st := newStore(tx)
		if err := lockPassword(ctx, st, p.UserID, was, errWrongPassword); err != nil {
			return err
		}
		if err := st.UpdateUserPassword(ctx, dbq.UpdateUserPasswordParams{ID: p.UserID, PasswordHash: hash}); err != nil {
			return err
		}
		if err := st.DeleteOtherUserSessions(ctx, dbq.DeleteOtherUserSessionsParams{UserID: p.UserID, KeepID: p.SessionID}); err != nil {
			return err
		}
		if err := s.endOtherSignIns(ctx, tx, p.UserID, p.CLISessionID, "password_reset"); err != nil {
			return err
		}
		return writeAudit(ctx, tx, "profile.password_change", p.OrgID, p.UserID)
	})
}

// RequestAccountDeletion emails the caller a confirmation link. The sole
// owner of any organization and the last instance admin cannot delete the
// account; the checks read every organization of the user, so the
// transaction runs as werbot_system and every statement is keyed by the
// caller's user. Past its limits (limitDeletion) it is
// apperr.ErrResourceExhausted; another refusal uses up no letter.
func (s *Service) RequestAccountDeletion(ctx context.Context) error {
	p, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	if err := s.learnPlans(ctx, uuid.Nil, p.UserID); err != nil {
		return err
	}
	// one place from the first check to the letter: a call that waits for a second one can give up
	return s.ChangingMembers(ctx, p.UserID, func(ctx context.Context) error {
		if err := dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error { return s.ensureAccountMayGo(ctx, tx, p.UserID) }); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second) // as in InviteMember, but the place comes free
		defer cancel()
		if err := s.limitDeletion(ctx, p); err != nil {
			return err
		}
		return dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error { return s.mailDeletion(ctx, tx, p) })
	})
}

// mailDeletion mails p the link of RequestAccountDeletion, if the account may still go.
func (s *Service) mailDeletion(ctx context.Context, tx pgx.Tx, p principal.Principal) error {
	st := newStore(tx)
	if err := s.ensureAccountMayGo(ctx, tx, p.UserID); err != nil {
		return err
	}
	u, err := readProfile(ctx, st, p)
	if err != nil {
		return err
	}
	raw, err := issueToken(ctx, st, tokenAccountDeletion, tokenClaims{UserID: &p.UserID, OrgID: &p.OrgID})
	if err != nil {
		return err
	}
	data := map[string]string{"url": s.cfg.WebURL + "/profile/delete/" + raw, "name": u.Name}
	if err := s.emails.EnqueueTx(ctx, tx, u.Email, "account_deletion", data); err != nil {
		return err
	}
	return writeAudit(ctx, tx, "profile.deletion_request", p.OrgID, p.UserID)
}

// accountTx runs fn, which deletes the account of p, as werbot_system in a place of p
// (ChangingMembers).
func (s *Service) accountTx(ctx context.Context, p principal.Principal, fn func(pgx.Tx) error) error {
	return s.ChangingMembers(ctx, p.UserID, func(ctx context.Context) error { return dbx.System(ctx, s.pool, dbx.ReasonSession, fn) })
}

// errNotDeleted: others hold the locks of the account.
var errNotDeleted = fmt.Errorf("the account has not been deleted, try again later: %w", apperr.ErrUnavailable)

// ConfirmAccountDeletion deletes the caller's account with a token from
// RequestAccountDeletion. It checks and locks the user's rows in every
// organization, so the transaction runs as werbot_system and every statement
// is keyed by the caller's user, except the token queries: they look the token
// up by the presented value. Another user's token gets the same answer as an
// unknown one, before anything is locked or spent. The account is locked
// before the token is spent (lock order: ensureDeletable); a second call with
// the token waits there and then finds no account. When the database gave up a
// wait, the account is still there (errNotDeleted).
func (s *Service) ConfirmAccountDeletion(ctx context.Context, token string) error {
	p, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	if err := s.learnPlans(ctx, uuid.Nil, p.UserID); err != nil {
		return err
	}
	err = s.accountTx(ctx, p, func(tx pgx.Tx) error {
		st := newStore(tx)
		owner, err := tokenUser(ctx, st, tokenAccountDeletion, token)
		if err != nil {
			return err
		}
		if owner == nil || *owner != p.UserID {
			return errInvalidToken
		}
		if err := s.ensureAccountMayGo(ctx, tx, p.UserID); err != nil {
			return err
		}
		if _, err := consumeToken(ctx, st, tokenAccountDeletion, token); err != nil {
			return err
		}
		if _, err := s.deleteAccount(ctx, tx, p.UserID); err != nil {
			return err
		}
		return writeAudit(ctx, tx, "profile.delete", p.OrgID, p.UserID)
	})
	if ctx.Err() == nil && apperr.IsBusy(err) {
		s.logger().WarnContext(ctx, "database busy: the deletion of an account is given up", "user_id", p.UserID, "err", err)
		return errNotDeleted
	}
	return err
}
