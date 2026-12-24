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
// before the last revoke of the member's sessions (membership.sessions_revoked_at).
var ErrSessionsRevoked = fmt.Errorf("sessions revoked: %w", apperr.ErrPermissionDenied)

// revokedSince reads whether the member's sessions were revoked at or after
// $3 and holds the membership row FOR SHARE until the start commits: a
// concurrent revoke, which updates that row, either commits first and is seen
// here, or waits and then ends the session this start records. The user row is
// locked before it, as the session refers to the user and the deletion of an
// account locks the user, then the membership. As werbot_app it finds the user
// only when that is the user of the scope (dbx.InOrg); else there is no row, and
// the revoke is not checked without a word.
const revokedSince = `WITH u AS MATERIALIZED (SELECT id FROM users WHERE id = $2 FOR KEY SHARE)
	SELECT coalesce(m.sessions_revoked_at >= $3, false) FROM u JOIN membership m ON m.user_id = u.id
	WHERE m.org_id = $1 FOR SHARE OF m`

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
// sessions_revoked_at and of the authentication
// times Start compares with it, whichever replica reads it.
func (s *Service) Now(ctx context.Context) (t time.Time, err error) {
	err = dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&t)
	})
	return t, err
}
