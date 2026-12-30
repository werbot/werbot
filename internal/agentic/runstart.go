package agentic

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// startRun starts a run of agent agentID inside tx (audit agent.run.start):
// the shared body of StartRun and RunForSession. cliSessionID is the CLI
// session that opens the run (nil: none); its revoke ends the run. An
// organization that is not active starts none (the errors of orgstate); it is
// locked first, as a change of its state locks it before the sessions and runs.
func startRun(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID, agentID uuid.UUID, client, reason string, cliSessionID *uuid.UUID) (Run, error) {
	if err := orgstate.RequireActive(ctx, tx, orgID); err != nil {
		return Run{}, err
	}
	g, err := openGate(ctx, st, orgID, agentID)
	if err != nil {
		return Run{}, err
	}
	if err := lockRunSession(ctx, st, orgID, cliSessionID); err != nil {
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
	// Not audit: the agent of the run is active, not the sponsor the row names.
	return run, auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorUserID: &g.SponsorUserID, ActorKind: "user",
		Action: "agent.run.start", TargetType: "agent_run", TargetID: run.ID.String(), IP: clientip.From(ctx), Data: data,
		ActorAgentID: &agentID})
}

// openGate reads the state of agent agentID for a new run and refuses a
// frozen or locked one and the agent of support.
func openGate(ctx context.Context, st *dbq.Queries, orgID, agentID uuid.UUID) (dbq.AgentGateRow, error) {
	g, err := st.AgentGate(ctx, dbq.AgentGateParams{OrgID: orgID, AgentID: agentID})
	if errors.Is(err, pgx.ErrNoRows) {
		return g, errAgentNotFound
	}
	if err != nil {
		return g, err
	}
	if g.Support {
		return g, errSupportSponsor
	}
	return g, gate(g.Status, g.Locked)
}

// lockRunSession locks the CLI session cliSessionID (nil: none) the run is
// opened from until tx ends, so a revoke of it either ends the run or makes
// this start fail: a session revoked meanwhile is errSessionGone.
func lockRunSession(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, cliSessionID *uuid.UUID) error {
	if cliSessionID == nil {
		return nil
	}
	_, err := st.LockRunSession(ctx, dbq.LockRunSessionParams{OrgID: orgID, ID: *cliSessionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errSessionGone
	}
	return err
}
