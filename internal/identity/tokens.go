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
)

// Kinds of one-time token.
const (
	tokenInvite          = "invite"
	tokenPasswordReset   = "password_reset"
	tokenAccountDeletion = "account_deletion"
	tokenMFALogin        = "mfa_login"
	tokenEmailChange     = "email_change"
)

var tokenTTL = map[string]time.Duration{
	tokenInvite:          7 * 24 * time.Hour,
	tokenPasswordReset:   time.Hour,
	tokenAccountDeletion: time.Hour,
	tokenMFALogin:        MFATokenTTL,
	tokenEmailChange:     time.Hour, // as a password reset
}

// tokenClaims is what a token grants; empty fields are stored as NULL.
// LoginMethod and IdPID name the external login an mfa_login token finishes;
// its Role is no grant but the role the login's mapping gave, for the audit.
type tokenClaims struct {
	OrgID, UserID *uuid.UUID
	Email, Role   string
	LoginMethod   string
	IdPID         *uuid.UUID //nolint:revive // name fixed by contract
}

// issueToken stores a new token of kind and returns its raw value, which
// exists nowhere else: the database keeps only its hash.
func issueToken(ctx context.Context, st *dbq.Queries, kind string, c tokenClaims) (string, error) {
	ttl, ok := tokenTTL[kind]
	if !ok {
		return "", fmt.Errorf("unknown token kind %q", kind)
	}
	return issueTokenFor(ctx, st, kind, ttl, c)
}

// issueTokenFor is issueToken with a lifetime of its own.
func issueTokenFor(ctx context.Context, st *dbq.Queries, kind string, ttl time.Duration, c tokenClaims) (string, error) {
	raw, hash := newSecret()
	err := st.CreateOneTimeToken(ctx, dbq.CreateOneTimeTokenParams{
		TokenHash: hash, Kind: kind, OrgID: c.OrgID, UserID: c.UserID,
		Email: nullable(c.Email), Role: nullable(c.Role), LoginMethod: nullable(c.LoginMethod), IdpID: c.IdPID,
		TtlSeconds: ttl.Seconds(),
	})
	if err != nil {
		return "", err
	}
	return raw, nil
}

// errInvalidToken answers an unknown, wrong-kind, used or expired token.
var errInvalidToken = fmt.Errorf("invalid or expired token: %w", apperr.ErrNotFound)

// tokenUser returns the user a live token names, nil for none, without
// spending the token or locking anything; any other token is errInvalidToken.
func tokenUser(ctx context.Context, st *dbq.Queries, kind, raw string) (*uuid.UUID, error) {
	id, err := st.GetTokenUser(ctx, dbq.GetTokenUserParams{TokenHash: hashSecret(raw), Kind: kind})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errInvalidToken
	}
	return id, err
}

// consumeToken marks the token used and returns its claims. Run it in the
// transaction of the effect: if the effect fails, the token is not spent.
// The user of the token is locked first (lock order: ensureDeletable), as the
// effect changes the account or refers to it. An unknown, wrong-kind, used or
// expired token is errInvalidToken and locks nobody.
func consumeToken(ctx context.Context, st *dbq.Queries, kind, raw string) (tokenClaims, error) {
	userID, err := tokenUser(ctx, st, kind, raw)
	if err != nil {
		return tokenClaims{}, err
	}
	if userID != nil {
		if err := st.LockUser(ctx, *userID); err != nil {
			return tokenClaims{}, err
		}
	}
	return spendToken(ctx, st, kind, raw)
}

// spendToken is consumeToken for a caller that has locked the token's user.
func spendToken(ctx context.Context, st *dbq.Queries, kind, raw string) (tokenClaims, error) {
	row, err := st.ConsumeOneTimeToken(ctx, dbq.ConsumeOneTimeTokenParams{TokenHash: hashSecret(raw), Kind: kind})
	if errors.Is(err, pgx.ErrNoRows) {
		return tokenClaims{}, errInvalidToken
	}
	if err != nil {
		return tokenClaims{}, err
	}
	c := tokenClaims{OrgID: row.OrgID, UserID: row.UserID}
	if row.Email != nil {
		c.Email = *row.Email
	}
	if row.Role != nil {
		c.Role = *row.Role
	}
	return c, nil
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
