package identity

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// errNobody takes back what RequestPasswordReset did for an address without an account.
var errNobody = errors.New("no such account")

// RequestPasswordReset emails a reset link when the address belongs to a
// user. It returns nil either way, so the answer never reveals an account;
// the rate limits are counted before the lookup, so they answer alike too. That
// of the address is its own: no other letter to the address keeps a reset back. For an
// address of nobody it does the same work and takes it back, so the time of the
// answer reveals nothing either.
func (s *Service) RequestPasswordReset(ctx context.Context, email string) error {
	email = normalizeEmail(email)
	if err := s.limitLoginIP(ctx); err != nil {
		return err
	}
	if err := s.limit(ctx, "reset:"+email, ResetPerEmail, time.Hour); err != nil {
		return err
	}
	return dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		st := newStore(tx)
		u, err := st.GetResetUser(ctx, email)
		nobody := errors.Is(err, pgx.ErrNoRows)
		if err != nil && !nobody {
			return err
		}
		err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { //nolint:forbidigo // savepoint on the caller's tx, not a pool
			if err := s.sendReset(ctx, sp, u, email); err != nil {
				return err
			}
			if nobody {
				return errNobody
			}
			return nil
		})
		if errors.Is(err, errNobody) {
			return nil
		}
		return err
	})
}

// sendReset emails u a reset link to email and writes the event; the zero u is nobody.
func (s *Service) sendReset(ctx context.Context, tx pgx.Tx, u dbq.GetResetUserRow, email string) error {
	claims, send := tokenClaims{UserID: &u.ID, Email: email}, s.emails.EnqueueTx
	if u.ID == uuid.Nil {
		claims.UserID, send = nil, s.emails.RehearseTx // the token table refuses an unknown user
	}
	raw, err := issueToken(ctx, newStore(tx), tokenPasswordReset, claims)
	if err != nil {
		return err
	}
	data := map[string]string{"url": s.cfg.WebURL + "/reset-password/" + raw, "name": u.Name}
	if err := send(ctx, tx, email, "password_reset", data); err != nil {
		return err
	}
	return writeUserAudit(ctx, tx, "auth.password_reset_request", u.OrgID, u.ID)
}

// ResetPassword sets a new password with a reset token and signs the user out
// everywhere, CLI sessions included, and ends their support access to other
// organizations: somebody else may have known the old password. A bad password leaves the token unspent.
// The reset verifies the email the link was sent to, while it is still the
// user's.
func (s *Service) ResetPassword(ctx context.Context, token, newPassword string) error {
	if err := validatePassword(newPassword); err != nil {
		return err
	}
	hash, err := hashPassword(ctx, newPassword) // outside the transaction: argon2 holds no connection
	if err != nil {
		return err
	}
	return dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		st := newStore(tx)
		c, err := consumeToken(ctx, st, tokenPasswordReset, token)
		if err != nil {
			return err
		}
		if c.UserID == nil {
			return errInvalidToken
		}
		if err := st.UpdateUserPassword(ctx, dbq.UpdateUserPasswordParams{ID: *c.UserID, PasswordHash: hash}); err != nil {
			return err
		}
		if err := markEmailVerified(ctx, tx, *c.UserID, c.Email); err != nil {
			return err
		}
		// The support accesses do not come last here, as they do when the person is disabled
		// (support_access_over): SCIM of the organization that gets support has the access and then waits
		// for the sign-ins there, which this would have ended. So they come before the
		// sign-ins, and the rest has a limit. The own memberships come first: whoever
		// disables the person there has the sign-ins and then waits for the accesses.
		if err := st.ShareOwnMemberships(ctx, *c.UserID); err != nil {
			return err
		}
		if tx, err = dbx.EndingSupport(ctx, tx, uuid.Nil, *c.UserID); err != nil {
			return err
		}
		st = newStore(tx)
		if err := st.EndSupportAccess(ctx, *c.UserID); err != nil {
			return err
		}
		if err := st.DeleteUserSessions(ctx, *c.UserID); err != nil {
			return err
		}
		if err := s.endOtherSignIns(ctx, tx, *c.UserID, uuid.Nil, "password_reset"); err != nil {
			return err
		}
		orgID, err := resetOrg(ctx, st, *c.UserID)
		if err != nil {
			return err
		}
		return writeUserAudit(ctx, tx, "auth.password_reset", orgID, *c.UserID)
	})
}

// endOtherSignIns ends in every organization of userID what a new password or
// email leaves besides the browser sessions: the logins that wait for their
// second factor, the waiting email change links, the CLI codes that a session which stays has approved (the
// others went with theirs) and the CLI sessions but keep (uuid.Nil: none is
// kept), revoked with reason, with the agent runs they opened. Loopback codes,
// device codes, logins and CLI sessions are in the order of revokeSessions. The
// caller holds the user's row by LockUser, for which every sign-in waits.
func (s *Service) endOtherSignIns(ctx context.Context, tx pgx.Tx, userID, keep uuid.UUID, reason string) error {
	st := newStore(tx)
	if err := st.DeleteApprovedAuthRequests(ctx, userID); err != nil {
		return err
	}
	if err := st.DeleteApprovedDeviceCodes(ctx, userID); err != nil {
		return err
	}
	if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: userID, Kind: tokenMFALogin}); err != nil {
		return err
	}
	if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: userID, Kind: tokenEmailChange}); err != nil {
		return err
	}
	cli, err := st.RevokeUserCLISessions(ctx, dbq.RevokeUserCLISessionsParams{Reason: reason, UserID: userID, KeepID: keep})
	if err != nil {
		return err
	}
	return s.endSessionRuns(ctx, tx, cli, reason)
}

// resetOrg is the organization the reset audit of userID goes to: the user's
// first one, or nil without any.
func resetOrg(ctx context.Context, st *dbq.Queries, userID uuid.UUID) (*uuid.UUID, error) {
	id, err := st.GetUserOrg(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// writeUserAudit is writeAudit for users who may have no organization.
func writeUserAudit(ctx context.Context, tx pgx.Tx, action string, orgID *uuid.UUID, userID uuid.UUID) error {
	return auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: orgID, ActorUserID: &userID, ActorKind: "user", Action: action, IP: clientip.From(ctx),
	})
}
