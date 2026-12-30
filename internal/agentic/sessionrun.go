package agentic

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

var (
	errSessionGone = fmt.Errorf("client session is not active: %w", apperr.ErrUnauthenticated)
	// errRunPaused is never replaced by a new run: the sponsor resumes it.
	errRunPaused = fmt.Errorf("agent run is paused: %w", ErrRunNotActive)
)

// RunForSession returns the run of MCP client session cliSessionID of orgID:
// the live run of the session, else a new one for the session's agent (audit
// agent.run.start). A paused run is never replaced (ErrRunNotActive, "agent
// run is paused"); an ended or expired one is. A revoked, expired or foreign
// session is ErrUnauthenticated; a frozen or locked agent, and support as its
// sponsor, ErrPermissionDenied.
// client names the MCP client (1–128 printable characters).
func (s *Service) RunForSession(ctx context.Context, orgID, cliSessionID uuid.UUID, client string) (Run, error) {
	if err := validateRunInput(client, ""); err != nil {
		return Run{}, err
	}
	run, ok, err := s.latestSessionRun(ctx, orgID, cliSessionID)
	if err != nil || ok {
		return run, err
	}
	var runID uuid.UUID
	err = s.tx(ctx, orgID, uuid.Nil, func(st *dbq.Queries, tx pgx.Tx) (err error) {
		runID, err = openSessionRun(ctx, st, tx, orgID, cliSessionID, client)
		return err
	})
	if err != nil {
		return Run{}, err
	}
	return s.CheckRun(ctx, orgID, runID)
}

// latestSessionRun is the fast path: one read of the session's latest run,
// its gate and its sponsor's role. ok is false when a new run is needed or
// the session is not usable (the slow path tells which).
func (s *Service) latestSessionRun(ctx context.Context, orgID, cliSessionID uuid.UUID) (run Run, ok bool, err error) {
	var row dbq.SessionRunRow
	err = dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) (err error) {
		row, err = newStore(rd).SessionRun(ctx, dbq.SessionRunParams{OrgID: orgID, ID: cliSessionID})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Run{}, false, nil
	case err != nil:
		return Run{}, false, err
	case row.Support:
		return Run{}, false, errSupportSponsor
	case row.Paused:
		return Run{}, false, errRunPaused
	case !row.Live:
		return Run{}, false, nil
	}
	run, err = checkGate(dbq.RunGateRow{AgentRun: row.AgentRun, AgentStatus: row.AgentStatus,
		AgentLimits: row.AgentLimits, Active: true, Locked: row.Locked})
	run.SponsorRole = row.SponsorRole
	return run, err == nil, err
}

// openSessionRun is the slow path inside tx: lock the organization, which must
// be active (see startRun), the agent and the session, re-read its latest run (a
// concurrent call may have started one) and start a run when none is live. It
// returns the id of the live run.
func openSessionRun(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID, cliSessionID uuid.UUID, client string) (uuid.UUID, error) {
	if err := orgstate.RequireActive(ctx, tx, orgID); err != nil {
		return uuid.Nil, err
	}
	agentID, err := lockSession(ctx, st, orgID, cliSessionID)
	if err != nil {
		return uuid.Nil, err
	}
	last, err := st.SessionRun(ctx, dbq.SessionRunParams{OrgID: orgID, ID: cliSessionID})
	switch {
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, err
	case err == nil && last.Paused:
		return uuid.Nil, errRunPaused
	case err == nil && last.Live:
		return last.AgentRun.ID, nil
	}
	run, err := startRun(ctx, st, tx, orgID, agentID, client, "", &cliSessionID)
	return run.ID, err
}

// lockSession locks the agent of MCP session cliSessionID (KEY SHARE), then
// the session (LockSession), and returns the agent: agent before
// cli_session, as a freeze locks them. A session that is gone is
// errSessionGone.
func lockSession(ctx context.Context, st *dbq.Queries, orgID, cliSessionID uuid.UUID) (uuid.UUID, error) {
	_, err := st.LockSessionAgent(ctx, dbq.LockSessionAgentParams{OrgID: orgID, ID: cliSessionID})
	agentID := uuid.Nil
	if err == nil {
		agentID, err = st.LockSession(ctx, dbq.LockSessionParams{OrgID: orgID, ID: cliSessionID})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, errSessionGone
	}
	return agentID, err
}

// PreviewAgent returns the limits a run of sponsor's agent name would get:
// those of the existing agent, else the defaults. It creates nothing.
func (s *Service) PreviewAgent(ctx context.Context, orgID, sponsorID uuid.UUID, name string) (Limits, error) {
	if err := checkName(name); err != nil {
		return Limits{}, err
	}
	a, err := s.agentByName(ctx, orgID, sponsorID, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return Limits{}.WithDefaults(), nil
	}
	if err != nil {
		return Limits{}, err
	}
	return a.Limits.WithDefaults(), nil
}
