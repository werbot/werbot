package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

func readProfile(ctx context.Context, st *dbq.Queries, p principal.Principal) (User, error) {
	r, err := st.GetProfile(ctx, p.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, apperr.ErrUnauthenticated
	}
	return User{ID: r.ID, Email: r.Email, Login: r.Login, Name: r.Name, CreatedAt: r.CreatedAt}, err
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

// UpdateProfile sets the caller's name and email. A new email needs the
// current password; it ends the caller's other sessions and voids the reset
// links sent to the old address, in every organization of the user (see
// profileTx). An email used by another user is ErrAlreadyExists.
func (s *Service) UpdateProfile(ctx context.Context, name, email, currentPassword string) (User, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return User{}, err
	}
	newEmail, err := s.checkEmailChange(ctx, p, normalizeEmail(email), currentPassword)
	if err != nil {
		return User{}, err
	}
	var u User
	err = s.profileTx(ctx, p, newEmail != nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		if err := st.UpdateProfile(ctx, dbq.UpdateProfileParams{ID: p.UserID, Name: name, Email: newEmail}); err != nil {
			return err
		}
		var data map[string]any
		if newEmail != nil {
			if err := st.DeleteOtherUserSessions(ctx, dbq.DeleteOtherUserSessionsParams{UserID: p.UserID, KeepID: p.SessionID}); err != nil {
				return err
			}
			if err := st.VoidPasswordResetTokens(ctx, p.UserID); err != nil {
				return err
			}
			data = map[string]any{"email_changed": true}
		}
		if u, err = readProfile(ctx, st, p); err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "profile.update", IP: clientip.From(ctx), Data: data,
		})
	})
	if isUniqueViolation(err) {
		return User{}, fmt.Errorf("email already in use: %w", apperr.ErrAlreadyExists)
	}
	return u, err
}

// profileTx runs fn, a profile update of p, in p's organization; an email
// change ends the user's sessions in every organization, so it runs as
// werbot_system and every statement of fn is keyed by p's user.
func (s *Service) profileTx(ctx context.Context, p principal.Principal, emailChanged bool, fn func(pgx.Tx) error) error {
	if emailChanged {
		return dbx.System(ctx, s.pool, dbx.ReasonSession, fn)
	}
	return dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, fn)
}

// checkEmailChange returns &email when it differs from the caller's email and
// password is the current one, or nil when the email stays. The password is
// verified outside any transaction: argon2 holds no connection.
func (s *Service) checkEmailChange(ctx context.Context, p principal.Principal, email, password string) (*string, error) {
	var hash string
	changed := false
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		u, err := readProfile(ctx, st, p)
		if err != nil || u.Email == email {
			return err
		}
		changed = true
		hash, err = st.GetPasswordHash(ctx, p.UserID)
		return err
	})
	if err != nil || !changed {
		return nil, err
	}
	if err := checkCurrentPassword(ctx, hash, password); err != nil {
		return nil, err
	}
	return &email, nil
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
	return dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
		st := newStore(tx)
		hash, err := st.GetPasswordHash(ctx, p.UserID)
		if err != nil {
			return err
		}
		if err := checkCurrentPassword(ctx, hash, current); err != nil {
			return err
		}
		if hash, err = hashPassword(ctx, next); err != nil {
			return err
		}
		if err := st.UpdateUserPassword(ctx, dbq.UpdateUserPasswordParams{ID: p.UserID, PasswordHash: hash}); err != nil {
			return err
		}
		if err := st.DeleteOtherUserSessions(ctx, dbq.DeleteOtherUserSessionsParams{UserID: p.UserID, KeepID: p.SessionID}); err != nil {
			return err
		}
		if err := s.revokePasswordCLISessions(ctx, tx, st, dbq.RevokeUserCLISessionsParams{UserID: p.UserID, KeepID: p.CLISessionID}); err != nil {
			return err
		}
		return writeAudit(ctx, tx, "profile.password_change", p.OrgID, p.UserID)
	})
}

// RequestAccountDeletion emails the caller a confirmation link. The sole
// owner of any organization cannot delete the account; the check reads every
// organization of the user, so the transaction runs as werbot_system and
// every statement is keyed by the caller's user.
func (s *Service) RequestAccountDeletion(ctx context.Context) error {
	p, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	return dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
		st := newStore(tx)
		if err := ensureNotSoleOwner(ctx, st, p.UserID); err != nil {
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
	})
}

// ConfirmAccountDeletion deletes the caller's account with a token from
// RequestAccountDeletion. It checks and locks the user's rows in every
// organization, so the transaction runs as werbot_system and every statement
// is keyed by the caller's user, except ConsumeOneTimeToken: it looks the
// token up by the presented value, and the c.UserID == p.UserID check then
// refuses another user's token with the same ErrNotFound as an unknown one,
// rolling back so that token stays unspent.
func (s *Service) ConfirmAccountDeletion(ctx context.Context, token string) error {
	p, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	return dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
		st := newStore(tx)
		c, err := consumeToken(ctx, st, tokenAccountDeletion, token)
		if err != nil {
			return err
		}
		if c.UserID == nil || *c.UserID != p.UserID {
			return fmt.Errorf("invalid or expired token: %w", apperr.ErrNotFound)
		}
		if err := ensureNotSoleOwner(ctx, st, p.UserID); err != nil {
			return err
		}
		if err := st.LockUserMemberships(ctx, p.UserID); err != nil {
			return err
		}
		if err := st.LockUserAgents(ctx, p.UserID); err != nil {
			return err
		}
		if err := st.DeleteUser(ctx, p.UserID); err != nil {
			return err
		}
		return writeAudit(ctx, tx, "profile.delete", p.OrgID, p.UserID)
	})
}
