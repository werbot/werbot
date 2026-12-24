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
// asks none. The caller has recorded the revoke on the membership in tx
// (sessions_revoked_at, by DisableMembership or RecordSignOut in
// internal/identity), or deletes the membership in it: Start waits for tx and
// then refuses a session of the user authenticated at or before the revoke,
// one still in flight now included.
func (s *Service) TerminateUserSessions(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) error {
	rows, err := dbq.New(tx).TerminateUserSessions(ctx, dbq.TerminateUserSessionsParams{OrgID: orgID, UserID: userID, Reason: reason})
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := askedToEnd(ctx, tx, orgID, r.ID, r.GatewayInstanceID, reason); err != nil {
			return err
		}
	}
	return nil
}

// TerminateSupportSessions is TerminateUserSessions for the open sessions that the
// support access requestID started in orgID, whoever they belong to now. It is for an
// access that has ended: nothing keeps a new session from starting.
func (s *Service) TerminateSupportSessions(ctx context.Context, tx pgx.Tx, orgID, requestID uuid.UUID, reason string) error {
	rows, err := dbq.New(tx).TerminateSupportSessions(ctx, dbq.TerminateSupportSessionsParams{OrgID: orgID, SupportRequestID: requestID, Reason: reason})
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := askedToEnd(ctx, tx, orgID, r.ID, r.GatewayInstanceID, reason); err != nil {
			return err
		}
	}
	return nil
}

// askedToEnd audits the terminate request of the session id by the system and tells
// its gateway instance; nil: none serves it.
func askedToEnd(ctx context.Context, tx pgx.Tx, orgID, id uuid.UUID, instance *uuid.UUID, reason string) error {
	if err := auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &orgID, ActorKind: "system", Action: "session.terminate",
		TargetType: "session", TargetID: id.String(), IP: clientip.From(ctx), Data: map[string]any{"reason": reason},
	}); err != nil || instance == nil {
		return err
	}
	return dbq.New(tx).NotifySessionTerminate(ctx, instance.String()+":"+id.String())
}
