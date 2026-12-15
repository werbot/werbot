package agentic

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
)

// startRun starts a run of agent agentID inside tx (audit agent.run.start):
// the shared body of StartRun and RunForSession. cliSessionID is the CLI
// session that opens the run (nil: none); its revoke ends the run.
func startRun(ctx context.Context, st Store, tx pgx.Tx, orgID, agentID uuid.UUID, client, reason string, cliSessionID *uuid.UUID) (Run, error) {
	g, err := st.AgentGate(ctx, dbq.AgentGateParams{OrgID: orgID, AgentID: agentID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, errAgentNotFound
	}
	if err != nil {
		return Run{}, err
	}
	if err := gate(g.Status, g.Locked); err != nil {
		return Run{}, err
	}
	l, err := parseLimits(g.Limits)
	if err != nil {
		return Run{}, fmt.Errorf("agentic: limits of agent %s: %w", agentID, err)
	}
	l = l.WithDefaults()
	maxActions, maxConcurrent := int32(l.MaxActions), int32(l.MaxConcurrent) //nolint:gosec // parseLimits bounds them: <= 10000, <= 32
	row, err := st.InsertRun(ctx, dbq.InsertRunParams{OrgID: orgID, AgentID: agentID, SponsorUserID: g.SponsorUserID,
		Client: client, Reason: reason, MaxActions: maxActions, MaxConcurrent: maxConcurrent,
		CliSessionID: cliSessionID, MaxDurationSecs: l.MaxDuration.Seconds()})
	if err != nil {
		return Run{}, err
	}
	run := toRun(row)
	data := map[string]any{"agent_id": agentID, "client": client, "reason": reason}
	if cliSessionID != nil {
		data["cli_session_id"] = *cliSessionID
	}
	return run, audit(ctx, tx, orgID, "user", &g.SponsorUserID, "agent.run.start", "agent_run", run.ID, data)
}
