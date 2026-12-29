package agentic_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

const setState = "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1"

// runStarts are the ways to a new run of an agent of f's member; each has an
// agent and a session of its own.
func runStarts(t *testing.T, svc *agentic.Service, pool *pgxpool.Pool, f dbtest.Fixture) map[string]func() error {
	t.Helper()
	a, err := svc.EnsureAgent(t.Context(), f.OrgID, f.MemberID, "exchange")
	require.NoError(t, err)
	exchange := f.MCPSession(t, pool, f.MemberID, a.ID)
	_, mcp := mcpSession(t, pool, f)
	return map[string]func() error{
		"token exchange": func() error { _, err := svc.StartRun(t.Context(), a, "werbot-agent", "", &exchange); return err },
		"MCP call":       func() error { _, err := svc.RunForSession(t.Context(), f.OrgID, mcp, "claude-code"); return err },
	}
}

// TestAgentRunInactiveOrg: no run starts in an organization that is not active,
// also from a session that is still live, and nothing is written; a run starts
// again after the resumption, and in another organization at any time.
func TestAgentRunInactiveOrg(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	b := dbtest.Seed(t, sys)
	inA, inB := runStarts(t, svc, pool, f), runStarts(t, svc, pool, b)
	runs := func(org uuid.UUID) (n int) {
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM agent_run WHERE org_id = $1", org).Scan(&n))
		return n
	}
	for state, want := range map[string]error{orgstate.Suspended: orgstate.ErrSuspended, orgstate.Blocked: orgstate.ErrBlocked, orgstate.PendingDeletion: orgstate.ErrPendingDeletion} {
		exec(t, sys, setState, f.OrgID, orgstate.Active)
		for way, start := range inA {
			require.NoError(t, start(), "%s: active", way)
		}
		exec(t, sys, "UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = 'done' WHERE org_id = $1", f.OrgID)
		before := runs(f.OrgID)
		exec(t, sys, setState, f.OrgID, state)
		for way, start := range inA {
			err := start()
			require.ErrorIs(t, err, want, way)
			assert.ErrorIs(t, err, apperr.ErrFailedPrecondition, way)
			require.NoError(t, inB[way](), "%s: organization B", way)
		}
		assert.Equal(t, before, runs(f.OrgID), state)
	}
	exec(t, sys, setState, f.OrgID, orgstate.Active)
	for way, start := range inA {
		require.NoError(t, start(), "%s: active again", way)
	}
}

// TestAgentRunDuringSuspension: a run and a suspension that meet leave no run of
// the ended session, whichever commits first, and do not deadlock: both lock the
// organization before the session.
func TestAgentRunDuringSuspension(t *testing.T) {
	const gate = "SELECT 1 FROM organization WHERE id = $1 FOR UPDATE"
	for _, way := range []string{"token exchange", "MCP call"} {
		for _, runFirst := range []bool{true, false} {
			svc, pool, f := newTestService(t)
			sys := dbtest.SystemPool(t, pool)
			start := runStarts(t, svc, pool, f)[way]
			suspend := func() error {
				return dbx.System(t.Context(), pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
					if _, err := tx.Exec(t.Context(), setState, f.OrgID, orgstate.Suspended); err != nil {
						return err
					}
					rows, err := tx.Query(t.Context(), "UPDATE cli_session SET revoked_at = now() WHERE org_id = $1 RETURNING id", f.OrgID)
					if err != nil {
						return err
					}
					ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
					if err != nil {
						return err
					}
					return svc.EndSessionRuns(t.Context(), tx, ids, "org_state")
				})
			}
			if runFirst {
				started, suspended := dbtest.InOrder(t, sys, start, suspend, gate, f.OrgID)
				require.NoError(t, started, way)
				require.NoError(t, suspended, way)
			} else {
				suspended, started := dbtest.InOrder(t, sys, suspend, start, gate, f.OrgID)
				require.NoError(t, suspended, way)
				require.ErrorIs(t, started, orgstate.ErrSuspended, way)
			}
			var n int
			require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM agent_run WHERE org_id = $1 AND status = 'running'", f.OrgID).Scan(&n))
			assert.Zero(t, n, "%s, the run first: %t", way, runFirst)
		}
	}
}
