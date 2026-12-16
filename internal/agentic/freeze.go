package agentic

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
)

// FreezeAgentTx freezes the active agent agentID of sponsorID in orgID in
// tx, the caller's transaction: audit agent.update {status frozen, reason}
// by actor (nil: the system), and the agent's profiles are revoked
// (agent_frozen) as UpdateAgent does. A frozen agent is nil and writes
// nothing; another sponsor's, another organization's or an unknown agent
// is ErrNotFound and leaves tx usable.
func (s *Service) FreezeAgentTx(ctx context.Context, tx pgx.Tx, orgID, sponsorID, agentID uuid.UUID, actor *uuid.UUID, reason string) error {
	st := newStore(tx)
	row, err := st.LockAgent(ctx, dbq.LockAgentParams{OrgID: orgID, ID: agentID})
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && row.SponsorUserID != sponsorID:
		return errAgentNotFound
	case err != nil:
		return err
	case row.Status == "frozen":
		return nil
	}
	if err := st.UpdateAgent(ctx, dbq.UpdateAgentParams{Limits: row.Limits, Status: "frozen", OrgID: orgID, ID: agentID}); err != nil {
		return err
	}
	if err := audit(ctx, tx, orgID, auditlog.ActorKind(actor), actor, "agent.update", "agent", agentID,
		map[string]any{"limits": json.RawMessage(row.Limits), "status": "frozen", "reason": reason}); err != nil {
		return err
	}
	if s.cfg.RevokeProfiles == nil {
		return nil
	}
	by := uuid.Nil // the system
	if actor != nil {
		by = *actor
	}
	return s.revokeAgentSessions(ctx, tx, orgID, agentID, by)
}

// revokeAgentSessions revokes the profiles and MCP client sessions of
// agentID in tx as by (uuid.Nil: the system), reason agent_frozen, and ends
// the runs those sessions opened.
func (s *Service) revokeAgentSessions(ctx context.Context, tx pgx.Tx, orgID, agentID, by uuid.UUID) error {
	const reason = "agent_frozen"
	ids, err := s.cfg.RevokeProfiles(ctx, tx, orgID, agentID, by, reason)
	if err != nil {
		return err
	}
	return s.EndSessionRuns(ctx, tx, ids, reason)
}
