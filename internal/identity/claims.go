package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// UserClaims are the facts about a user an application may be told: the
// profile and the names of the user's teams in one organization.
type UserClaims struct {
	Email, Login, Name string
	EmailVerified      bool     // the user has proven the mailbox of Email
	Groups             []string // team names, ascending
}

// UserClaims returns the claims of userID in orgID; a user who is not a
// member of orgID is ErrNotFound.
func (s *Service) UserClaims(ctx context.Context, orgID, userID uuid.UUID) (UserClaims, error) {
	var out UserClaims
	err := dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		r, err := dbq.New(tx).UserClaims(ctx, dbq.UserClaimsParams{OrgID: orgID, UserID: userID})
		out = UserClaims{Email: r.Email, Login: r.Login, Name: r.Name, EmailVerified: r.EmailVerified, Groups: r.Groups}
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return UserClaims{}, fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	return out, err
}
