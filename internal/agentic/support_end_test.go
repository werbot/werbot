package agentic_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestSupportAgentsAfterEnd: the lists of agents and runs name support as the sponsor while
// the access runs. Afterwards they have no row of it, so none without a name.
func TestSupportAgentsAfterEnd(t *testing.T) {
	svc, pool, f := newTestService(t)
	dbtest.Unchanged(t, pool, dbtest.NewFullTenant(t, pool, "b").ID)
	support, request := dbtest.NewSupport(t, pool, dbtest.Tenant{ID: f.OrgID, Name: "a"})
	dbtest.GrantSupport(t, pool, request)
	for _, sponsor := range []uuid.UUID{f.MemberID, support} {
		dbtest.AgentRun(t, pool, f.OrgID, dbtest.Agent(t, pool, f.OrgID, sponsor, "claude"), 10, 4)
	}
	sponsors := func() (agents, runs []uuid.UUID) {
		as, err := svc.ListAgents(bg, f.Principal(f.OwnerID))
		require.NoError(t, err)
		for _, a := range as {
			assert.NotEmpty(t, a.SponsorLogin)
			agents = append(agents, a.SponsorID)
		}
		rs, _, err := svc.ListRuns(bg, f.Principal(f.OwnerID), agentic.RunFilter{})
		require.NoError(t, err)
		for _, r := range rs {
			runs = append(runs, r.SponsorID)
		}
		return agents, runs
	}
	agents, runs := sponsors()
	assert.ElementsMatch(t, []uuid.UUID{f.MemberID, support}, agents)
	assert.ElementsMatch(t, []uuid.UUID{f.MemberID, support}, runs)
	dbtest.EndSupport(t, pool, request)
	agents, runs = sponsors()
	assert.Equal(t, []uuid.UUID{f.MemberID}, agents)
	assert.Equal(t, []uuid.UUID{f.MemberID}, runs)
}
