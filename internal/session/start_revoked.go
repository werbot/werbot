package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// ErrSessionsRevoked refuses a session whose user was authenticated at or
// before the last revoke of the member's sessions (TerminateUserSessions).
var ErrSessionsRevoked = fmt.Errorf("sessions revoked: %w", apperr.ErrPermissionDenied)

// revokedSince reads whether the member's sessions were revoked at or after
// $3 and holds the membership row FOR SHARE until the start commits: a
// concurrent revoke, which updates that row, either commits first and is seen
// here, or waits and then ends the session this start records.
const revokedSince = `SELECT coalesce(sessions_revoked_at >= $3, false) FROM membership
	WHERE org_id = $1 AND user_id = $2 FOR SHARE`

// checkRevoked refuses p when its user was authenticated (p.AuthAt) at or
// before the member's last sessions revoke; no AuthAt checks nothing, and a
// non-member is left to the insert.
func checkRevoked(ctx context.Context, tx pgx.Tx, p Start) error {
	if p.AuthAt.IsZero() {
		return nil
	}
	var revoked bool
	err := tx.QueryRow(ctx, revokedSince, p.OrgID, p.UserID, p.AuthAt).Scan(&revoked)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	case revoked:
		return ErrSessionsRevoked
	}
	return nil
}

// Now is the database clock (clock_timestamp()), the one clock of
// sessions_revoked_at (TerminateUserSessions) and of the authentication
// times Start compares with it, whichever replica reads it.
func (s *Service) Now(ctx context.Context) (t time.Time, err error) {
	err = dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&t)
	})
	return t, err
}
