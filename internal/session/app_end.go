package session

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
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
	return auditAppEnd(ctx, tx, orgID, r.ID, r.ResourceID, reason)
}

// RevokeAppSession revokes the app session of tokenHash in the pool
// gatewayID of orgID (logout of the https front) and audits app.session.end
// with reason logout; it reports whether one was revoked. None (unknown,
// another pool's or organization's, already revoked) is no error.
func (s *Service) RevokeAppSession(ctx context.Context, orgID, gatewayID uuid.UUID, tokenHash [32]byte) (bool, error) {
	revoked := false
	err := dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		r, err := dbq.New(tx).RevokeAppSessionByToken(ctx, dbq.RevokeAppSessionByTokenParams{TokenHash: tokenHash[:], OrgID: orgID, GatewayID: gatewayID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		revoked = true
		return auditAppEnd(ctx, tx, orgID, r.ID, r.ResourceID, "logout")
	})
	return revoked, err
}

// auditAppEnd audits the end of app session id on resource for reason.
func auditAppEnd(ctx context.Context, tx pgx.Tx, orgID, id, resource uuid.UUID, reason string) error {
	return auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &orgID, ActorKind: "gateway", Action: "app.session.end",
		TargetType: "resource", TargetID: resource.String(),
		Data: map[string]any{"app_session_id": id.String(), "reason": reason},
	})
}
