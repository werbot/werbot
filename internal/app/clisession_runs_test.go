package app

import (
	"context"
	"log/slog"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestRevokedCLISessionEndsRuns: every way to revoke a CLI session (an MCP
// client's or an agent profile's) ends the agent run it opened, in the revoke's transaction: status ended,
// end_reason cli_session_revoked, one agent.run.end by the system naming
// the session and the revoke. The snapshot then blocks the run, so the
// gateways close its warm sessions at once instead of after WarmIdle.
func TestRevokedCLISessionEndsRuns(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	ctx := context.Background()
	for revokeReason, revoke := range map[string]func(session, agent uuid.UUID) error{
		"revoked": func(session, _ uuid.UUID) error {
			return s.d.Identity.RevokeCLISession(ctx, f.Principal(f.MemberID), session, "revoked")
		},
		"idp_recheck": func(uuid.UUID, uuid.UUID) error {
			return s.d.Identity.RevokeUserSessions(ctx, f.OrgID, f.MemberID, "idp_recheck")
		},
		"agent_frozen": func(_, agent uuid.UUID) error {
			_, err := s.d.Agents.UpdateAgent(ctx, f.Principal(f.OwnerID), agentic.UpdateAgentInput{ID: agent, Status: "frozen"})
			return err
		},
	} {
		t.Run(revokeReason, func(t *testing.T) {
			agent := dbtest.Agent(t, s.pool, f.OrgID, f.MemberID, "claude-"+revokeReason)
			session := f.MCPSession(t, s.pool, f.MemberID, agent)
			run, err := s.d.Agents.RunForSession(ctx, f.OrgID, session, "claude-code")
			require.NoError(t, err)
			require.Equal(t, "running", run.Status, "positive control: a live run")

			require.NoError(t, revoke(session, agent))
			requireRunEnded(t, s.pool, run.ID, session, revokeReason)
			_, blocked, err := s.d.Agents.AgentsForSnapshot(ctx, f.OrgID)
			require.NoError(t, err)
			assert.Contains(t, blocked, run.ID, "the snapshot blocks the run")
		})
	}
	// A run exchanged from an agent profile's token (werbot mcp over stdio,
	// werbot agent run) ends with the profile.
	t.Run("profile_revoked", func(t *testing.T) {
		r := startAgentRig(t)
		_, prof, refresh := r.newAgentProfile(t, "ops")
		access, oauthErr := r.refreshProfile(t, refresh)
		require.Empty(t, oauthErr)
		code, _, oauthErr := r.exchangeAs(t, access, "ops")
		require.Equal(t, http.StatusOK, code, oauthErr)
		var run uuid.UUID
		require.NoError(t, r.sys.QueryRow(ctx, `SELECT r.id FROM agent_run r JOIN agent a ON a.id = r.agent_id
			WHERE a.name = 'ops' AND r.status = 'running'`).Scan(&run), "positive control: a live run")

		_, err := r.profiles().RevokeAgentProfile(ctx, connect.NewRequest(&werbotv1.RevokeAgentProfileRequest{Id: prof.GetId()}))
		require.NoError(t, err)
		requireRunEnded(t, r.pool, run, uuid.MustParse(prof.GetId()), "revoked")
	})
}

// requireRunEnded checks that run ended with the revoke of session for
// revokeReason: status ended, end_reason cli_session_revoked and one
// agent.run.end by the system naming the session and the revoke.
func requireRunEnded(t *testing.T, pool *pgxpool.Pool, run, session uuid.UUID, revokeReason string) {
	t.Helper()
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	var status, reason string
	require.NoError(t, sys.QueryRow(ctx, "SELECT status, coalesce(end_reason, '') FROM agent_run WHERE id = $1", run).Scan(&status, &reason))
	assert.Equal(t, "ended", status)
	assert.Equal(t, "cli_session_revoked", reason)
	var data map[string]any
	require.NoError(t, sys.QueryRow(ctx, `SELECT data FROM audit_event WHERE action = 'agent.run.end'
		AND target_id = $1 AND actor_kind = 'system'`, run.String()).Scan(&data))
	assert.Equal(t, map[string]any{"reason": "cli_session_revoked", "cli_session_id": session.String(),
		"revoke_reason": revokeReason}, data)
}

// TestDeprovisionEndsRunsAsSponsorDisabled: deprovision ends the runs a
// disabled sponsor's MCP client sessions opened with sponsor_disabled, the
// reason SIEM alerts key on, before it revokes the sessions.
func TestDeprovisionEndsRunsAsSponsorDisabled(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	ctx := context.Background()
	session := f.MCPSession(t, s.pool, f.MemberID, dbtest.Agent(t, s.pool, f.OrgID, f.MemberID, "claude"))
	run, err := s.d.Agents.RunForSession(ctx, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	require.Equal(t, "running", run.Status, "positive control: a live run")

	require.NoError(t, dbx.InOrg(ctx, s.pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return s.d.Identity.Deprovision(ctx, tx, f.OrgID, f.MemberID, identity.ReasonSCIM, "scim:test")
	}))
	var status, reason string
	require.NoError(t, s.sys.QueryRow(ctx, "SELECT status, coalesce(end_reason, '') FROM agent_run WHERE id = $1", run.ID).Scan(&status, &reason))
	assert.Equal(t, []string{"ended", "sponsor_disabled"}, []string{status, reason})
}
