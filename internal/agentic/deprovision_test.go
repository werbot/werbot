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
// runs of the sponsor end with the reason, each audited agent.run.end by the
// system; an ended run, another sponsor's run and the sponsor's run in
// another organization stay; a second call ends nothing.
func TestEndSponsorRuns(t *testing.T) {
	svc, pool, f := newTestService(t)
	mine, theirs := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude"), dbtest.Agent(t, pool, f.OrgID, f.OtherMemberID, "codex")
	running, paused, ended := dbtest.AgentRun(t, pool, f.OrgID, mine, 10, 2), dbtest.AgentRun(t, pool, f.OrgID, mine, 10, 2),
		dbtest.AgentRun(t, pool, f.OrgID, mine, 10, 2)
	other := dbtest.AgentRun(t, pool, f.OrgID, theirs, 10, 2)
	b := dbtest.Seed(t, pool)
	exec(t, pool, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", b.OrgID, f.MemberID)
	inB := dbtest.AgentRun(t, pool, b.OrgID, dbtest.Agent(t, pool, b.OrgID, f.MemberID, "claude"), 10, 2)
	pause(t, pool, paused, 1)
	end(t, pool, ended, "1 minute")
	require.Equal(t, "running", stateOf(t, pool, running).Status, "positive control")
	endRuns := func() (n int64) {
		require.NoError(t, dbx.InOrg(bg, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) (err error) {
			n, err = svc.EndSponsorRuns(bg, tx, f.OrgID, f.MemberID, "sponsor_disabled")
			return err
		}))
		return n
	}

	assert.EqualValues(t, 2, endRuns())
	for _, id := range []uuid.UUID{running, paused} {
		s := stateOf(t, pool, id)
		assert.Equal(t, "ended", s.Status)
		assert.True(t, s.Ended)
		require.NotNil(t, s.EndReason)
		assert.Equal(t, "sponsor_disabled", *s.EndReason)
	}
	assert.Equal(t, "client_exit", *stateOf(t, pool, ended).EndReason, "ended before: unchanged")
	assert.Equal(t, "running", stateOf(t, pool, other).Status, "another sponsor")
	assert.Equal(t, "running", stateOf(t, pool, inB).Status, "the same sponsor in another organization")
	got := events(t, pool, "agent.run.end")
	require.Len(t, got, 2)
	for _, e := range got {
		assert.Equal(t, "system", e.ActorKind)
		assert.Nil(t, e.Actor)
		assert.Equal(t, map[string]any{"reason": "sponsor_disabled"}, e.Data)
	}
	assert.ElementsMatch(t, []string{running.String(), paused.String()}, []string{got[0].TargetID, got[1].TargetID})

	assert.Zero(t, endRuns(), "a second call ends nothing")
	assert.Len(t, events(t, pool, "agent.run.end"), 2)
}
