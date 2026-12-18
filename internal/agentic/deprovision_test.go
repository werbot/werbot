package agentic_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestEndSponsorRuns: in the caller's transaction, the running and paused
// runs of the sponsor end with the reason sponsor_disabled, each audited agent.run.end by the
// system; an ended run, another sponsor's run and the sponsor's run in
// another organization stay; a second call ends nothing.
func TestEndSponsorRuns(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	mine, theirs := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude"), dbtest.Agent(t, pool, f.OrgID, f.OtherMemberID, "codex")
	running, paused, ended := dbtest.AgentRun(t, pool, f.OrgID, mine, 10, 2), dbtest.AgentRun(t, pool, f.OrgID, mine, 10, 2),
		dbtest.AgentRun(t, pool, f.OrgID, mine, 10, 2)
	other := dbtest.AgentRun(t, pool, f.OrgID, theirs, 10, 2)
	b := dbtest.Seed(t, pool)
	exec(t, sys, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", b.OrgID, f.MemberID)
	inB := dbtest.AgentRun(t, pool, b.OrgID, dbtest.Agent(t, pool, b.OrgID, f.MemberID, "claude"), 10, 2)
	pause(t, sys, paused, 1)
	end(t, sys, ended, "1 minute")
	require.Equal(t, "running", stateOf(t, sys, running).Status, "positive control")
	endRuns := func() {
		require.NoError(t, dbx.InOrg(bg, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			return svc.EndSponsorRuns(bg, tx, f.OrgID, f.MemberID)
		}))
	}

	endRuns()
	for _, id := range []uuid.UUID{running, paused} {
		s := stateOf(t, sys, id)
		assert.Equal(t, "ended", s.Status)
		assert.True(t, s.Ended)
		require.NotNil(t, s.EndReason)
		assert.Equal(t, "sponsor_disabled", *s.EndReason)
	}
	assert.Equal(t, "client_exit", *stateOf(t, sys, ended).EndReason, "ended before: unchanged")
	assert.Equal(t, "running", stateOf(t, sys, other).Status, "another sponsor")
	assert.Equal(t, "running", stateOf(t, sys, inB).Status, "the same sponsor in another organization")
	got := events(t, sys, "agent.run.end")
	require.Len(t, got, 2)
	for _, e := range got {
		assert.Equal(t, "system", e.ActorKind)
		assert.Nil(t, e.Actor)
		assert.Equal(t, map[string]any{"reason": "sponsor_disabled"}, e.Data)
	}
	assert.ElementsMatch(t, []string{running.String(), paused.String()}, []string{got[0].TargetID, got[1].TargetID})

	endRuns()
	assert.Len(t, events(t, sys, "agent.run.end"), 2, "a second call ends nothing")
}
