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

// queueAccount stands in the queue of the account $1, which has no organization, until the
// start commits: whoever deletes the account waits there and goes first.
const queueAccount = `SELECT pg_advisory_xact_lock_shared(support_end_queue('00000000-0000-0000-0000-000000000000', $1))`

// queueStart locks the account $2 and then stands in the queue of support_end_queue
// until the start commits: whoever waits there to change or end an access goes first. The
// account is locked before the membership, as the session refers to it and its deletion locks
// it, then the membership. As werbot_app it finds the account only when that is the user of the
// scope (dbx.InOrg).
const queueStart = `SELECT pg_advisory_xact_lock_shared(support_end_queue($1, u.id)) FROM (SELECT id FROM users WHERE id = $2 FOR KEY SHARE) u`

// revokedSince reads whether the member's sessions were revoked at or after
// $3 and holds the membership row FOR SHARE until the start commits: a
// concurrent revoke, which updates that row, either commits first and is seen
// here, or waits and then ends the session this start records. With $4 it finds only a
// temporary member, without it only a regular one, and not one who joined after $3: that
// sign-in belongs to an earlier membership.
const revokedSince = `SELECT coalesce(sessions_revoked_at >= $3, false) FROM membership
	WHERE org_id = $1 AND user_id = $2 AND (support_request_id IS NOT NULL) = $4 AND ($4 OR created_at <= $3) FOR SHARE`

// checkRevoked refuses p when its user was authenticated (p.AuthAt) at or
// before the member's last sessions revoke; no AuthAt checks nothing, and a
// non-member is left to the insert. It takes the queues first, in statements of their own in
// the same round trip: what the start waited for is seen after them. Whoever became a
// regular member after the sign-in signs in again: it belongs to what the person was before.
func checkRevoked(ctx context.Context, tx pgx.Tx, p Start) error {
	var b pgx.Batch
	b.Queue(queueAccount, p.UserID)
	b.Queue(queueStart, p.OrgID, p.UserID)
	var revoked bool
	var err error
	if !p.AuthAt.IsZero() {
		b.Queue(revokedSince, p.OrgID, p.UserID, p.AuthAt, false).QueryRow(func(r pgx.Row) error { err = r.Scan(&revoked); return nil })
	}
	if failed := tx.SendBatch(ctx, &b).Close(); failed != nil {
		return failed
	}
	if errors.Is(err, pgx.ErrNoRows) { // support, or no member
		if err = tx.QueryRow(ctx, revokedSince, p.OrgID, p.UserID, p.AuthAt, true).Scan(&revoked); errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, "SELECT true FROM membership WHERE org_id = $1 AND user_id = $2 AND support_request_id IS NULL", p.OrgID, p.UserID).Scan(&revoked)
		}
	}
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
