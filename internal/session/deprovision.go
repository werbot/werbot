package session

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/session/dbq"
)

// TerminateUserSessions asks, in tx, to end every open session of userID in
// orgID and of the agent runs the user sponsors that has no terminate request
// yet, with reason; each gets a session.terminate event by the system and,
// when an instance serves it, a NOTIFY werbot_session_terminate delivered at
// commit. A lost NOTIFY is resent by PendingTerminations. A second call
// asks none. It first records the revoke on the membership, which it locks:
// Start then refuses a session of the user authenticated at or before it, one
// still in flight now included.
func (s *Service) TerminateUserSessions(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) error {
	q := dbq.New(tx)
	if err := q.RecordSessionsRevoked(ctx, dbq.RecordSessionsRevokedParams{OrgID: orgID, UserID: userID}); err != nil {
		return err
	}
	rows, err := q.TerminateUserSessions(ctx, dbq.TerminateUserSessionsParams{OrgID: orgID, UserID: userID, Reason: reason})
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &orgID, ActorKind: "system", Action: "session.terminate",
			TargetType: "session", TargetID: r.ID.String(), IP: clientip.From(ctx), Data: map[string]any{"reason": reason},
		}); err != nil {
			return err
		}
		if r.GatewayInstanceID == nil {
			continue
		}
		if err := q.NotifySessionTerminate(ctx, r.GatewayInstanceID.String()+":"+r.ID.String()); err != nil {
			return err
		}
	}
	return nil
}
