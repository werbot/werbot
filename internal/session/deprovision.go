package session

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/session/dbq"
)

// TerminateUserSessions asks, in tx, to end every session of userID in orgID and of
// the agent runs the user sponsors that a gateway may still run and that has no terminate
// request yet, with reason, and returns how many it asked and how many of them are on a
// gateway that is away; each gets a session.terminate event by the system and,
// when an instance serves it, a NOTIFY werbot_session_terminate delivered at
// commit. A lost NOTIFY is resent by PendingTerminations. A second call
// asks none. The caller has recorded the revoke on the membership in tx
// (sessions_revoked_at, by DisableMembership or RecordSignOut in
// internal/identity), or deletes the membership in it: Start waits for tx and
// then refuses a session of the user authenticated at or before the revoke,
// one still in flight now included.
func (s *Service) TerminateUserSessions(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) (asked, away int, err error) {
	rows, err := dbq.New(tx).TerminateUserSessions(ctx, dbq.TerminateUserSessionsParams{OrgID: orgID, UserID: userID, Reason: reason})
	if err != nil {
		return 0, 0, err
	}
	for _, r := range rows {
		if r.GatewayAway {
			away++
		}
	}
	return len(rows), away, askedToEnd(ctx, tx, orgID, rows, reason)
}

// askPortion is how many sessions TerminateSupportSessions and EndOnInstances ask to end at once.
const askPortion = 2000

// TerminateSupportSessions is TerminateUserSessions for the sessions that the
// support access requestID started in orgID, whoever they belong to now. It is for an
// access that has ended: nothing keeps a new session from starting. It asks a portion of
// them, so that the caller can commit it and give others a turn; more: call it again.
func (s *Service) TerminateSupportSessions(ctx context.Context, tx pgx.Tx, orgID, requestID uuid.UUID, reason string) (more bool, err error) {
	rows, err := dbq.New(tx).TerminateSupportSessions(ctx, dbq.TerminateSupportSessionsParams{OrgID: orgID, SupportRequestID: requestID,
		Reason: reason, Portion: askPortion})
	if err != nil {
		return false, err
	}
	asked := make([]dbq.TerminateUserSessionsRow, len(rows))
	for i, r := range rows {
		asked[i] = dbq.TerminateUserSessionsRow{ID: r.ID, GatewayInstanceID: r.GatewayInstanceID}
	}
	return len(rows) == askPortion, askedToEnd(ctx, tx, orgID, asked, reason)
}

// askedToEnd audits the terminate requests of sessions by the system and tells their
// gateway instances. It takes a statement for each of the two, however many they are.
func askedToEnd(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, sessions []dbq.TerminateUserSessionsRow, reason string) error {
	if len(sessions) == 0 {
		return nil
	}
	ids, served := make([]uuid.UUID, len(sessions)), make([]string, 0, len(sessions))
	for i, r := range sessions {
		ids[i] = r.ID
		if r.GatewayInstanceID != nil { // else none serves it
			served = append(served, r.GatewayInstanceID.String()+":"+r.ID.String())
		}
	}
	if err := auditlog.WriteSessions(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "system", Action: "session.terminate",
		IP: clientip.From(ctx), Data: map[string]any{"reason": reason}}, ids); err != nil || len(served) == 0 {
		return err
	}
	return dbq.New(tx).NotifySessionsTerminate(ctx, served)
}
