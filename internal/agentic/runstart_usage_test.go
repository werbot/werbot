package agentic_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A run started by either path shows its agent to be active, never the
// sponsor, whom the audit row still names.
func TestRunStartCountsAgent(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	other := dbtest.Org(t, pool)
	usage := func(org uuid.UUID) []string {
		t.Helper()
		rows, err := sys.Query(bg, "SELECT kind || ':' || subject_id::text FROM usage_daily WHERE org_id = $1", org)
		require.NoError(t, err)
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return out
	}

	a := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "a1")
	_, err := svc.StartRun(bg, agentic.Agent{ID: a, OrgID: f.OrgID, SponsorID: f.MemberID}, "cli", "", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"agent:" + a.String()}, usage(f.OrgID), "StartRun")

	mcp, session := mcpSession(t, pool, f)
	_, err = svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"agent:" + a.String(), "agent:" + mcp.String()}, usage(f.OrgID), "RunForSession")
	assert.Empty(t, usage(other))

	started := events(t, sys, "agent.run.start")
	require.Len(t, started, 2)
	for _, e := range started {
		assert.Equal(t, &f.MemberID, e.Actor)
		assert.Equal(t, "user", e.ActorKind)
	}
}
