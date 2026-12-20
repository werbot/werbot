package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// markEmailVerified records in tx that the owner of userID proved the mailbox
// of email: an accepted invite, a password reset or a login whose identity
// provider vouched for the email. It marks nothing when users.email is no
// longer email.
func markEmailVerified(ctx context.Context, tx pgx.Tx, userID uuid.UUID, email string) error {
	return dbq.New(tx).MarkEmailVerified(ctx, dbq.MarkEmailVerifiedParams{ID: userID, Email: email})
}

// joinInvited verifies the invited email of userID and makes the user a
// member as the invite c says; an existing membership is ErrAlreadyExists. The
// user row changes first: a membership refers to it, and an account deletion
// between the two steps would deadlock (ensureNotLastInstanceAdmin).
func joinInvited(ctx context.Context, tx pgx.Tx, st *dbq.Queries, userID uuid.UUID, c tokenClaims) error {
	if err := markEmailVerified(ctx, tx, userID, c.Email); err != nil {
		return err
	}
	err := st.CreateMembership(ctx, dbq.CreateMembershipParams{OrgID: *c.OrgID, UserID: userID, Role: c.Role})
	if isUniqueViolation(err) {
		return fmt.Errorf("already a member: %w", apperr.ErrAlreadyExists)
	}
	return err
}

// UserByVerifiedEmail returns the enabled member of orgID whose verified
// email is email (any case, outer spaces ignored), in the caller's tx; ok is
// false when there is none.
func (s *Service) UserByVerifiedEmail(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, email string) (uuid.UUID, bool, error) {
	id, err := dbq.New(tx).UserByVerifiedEmail(ctx, dbq.UserByVerifiedEmailParams{OrgID: orgID, Email: normalizeEmail(email)})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return id, true, nil
}
