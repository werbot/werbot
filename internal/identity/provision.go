package identity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// ProvisionInput is a user an identity provider provisions (sdk).
type ProvisionInput = sdk.ProvisionInput

// Provision returns the user with in.Email and makes it a member of orgID in
// the caller's tx; an existing membership keeps its role and state. A new
// user (created) has no password, as an IdP signup: its login comes from
// in.LoginHint, else from the email; its name is in.Name, else the email.
// The caller audits.
func (s *Service) Provision(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, in ProvisionInput) (userID uuid.UUID, created bool, err error) {
	email := normalizeEmail(in.Email)
	if at := strings.LastIndexByte(email, '@'); at < 1 || at == len(email)-1 || len(email) > 254 {
		return uuid.Nil, false, fmt.Errorf("a valid email is required: %w", apperr.ErrInvalidArgument)
	}
	st := newStore(tx)
	userID, err = st.UserIDByEmail(ctx, email)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		created = true
		userID, err = createProvisioned(ctx, st, email, in)
	case err != nil:
		return uuid.Nil, false, err
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return userID, created, st.JoinOrg(ctx, dbq.JoinOrgParams{OrgID: orgID, UserID: userID})
}

// createProvisioned creates the user email of in without a password.
func createProvisioned(ctx context.Context, st *dbq.Queries, email string, in ProvisionInput) (uuid.UUID, error) {
	login, err := uniqueLogin(ctx, st, signupLogin(cmp.Or(strings.TrimSpace(in.LoginHint), email)))
	if err != nil {
		return uuid.Nil, err
	}
	name := cmp.Or(strings.TrimSpace(in.Name), email)
	if utf8.RuneCountInString(name) > 128 { // users.name CHECK
		name = login
	}
	return st.CreateUser(ctx, dbq.CreateUserParams{Email: email, Login: login, Name: name})
}
