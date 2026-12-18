package session

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/session/dbq"
)

// revokeAppSession revokes the app session of session id when it ends by
// logout or termination, and audits app.session.end in the same
// transaction; another reason, a session without one or one already
// revoked changes nothing.
func revokeAppSession(ctx context.Context, tx pgx.Tx, orgID, id uuid.UUID, reason string) error {
	if reason != "logout" && reason != "terminated" {
		return nil
	}
	r, err := dbq.New(tx).RevokeSessionAppSession(ctx, dbq.RevokeSessionAppSessionParams{SessionID: id, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &orgID, ActorKind: "gateway", Action: "app.session.end",
		TargetType: "resource", TargetID: r.ResourceID.String(),
		Data: map[string]any{"app_session_id": r.ID.String(), "reason": reason},
	})
}
