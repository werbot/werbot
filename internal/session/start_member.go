package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// memberNow reads whether the member $2 of $1 is enabled, its support access has not ended,
// if it is one, and its sessions were revoked at or after $3.
const memberNow = `SELECT disabled_at IS NULL AND (expires_at IS NULL OR expires_at > now()), coalesce(sessions_revoked_at >= $3, false)
	FROM membership WHERE org_id = $1 AND user_id = $2`

// CheckMember refuses p as Start does when its user is no enabled member of the organization
// or was signed out since p.AuthAt. It locks nothing and waits for no lock, so it comes before
// whatever a start waits for; Start asks again.
func (s *Service) CheckMember(ctx context.Context, p Start) error {
	var member, revoked bool
	err := dbx.ReadInOrg(s.pool, p.OrgID, p.UserID, func(r *dbx.Read) error {
		return r.QueryRow(ctx, memberNow, p.OrgID, p.UserID, p.AuthAt).Scan(&member, &revoked)
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errNotMember
	case err != nil:
		return fmt.Errorf("session: check the member: %w", err)
	case revoked && !p.AuthAt.IsZero():
		return ErrSessionsRevoked
	case !member:
		return errNotMember
	}
	return nil
}
