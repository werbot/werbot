package agentic_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestEnsureAgentLocked: while a lock holds the sponsor or all agents a new
// name is refused as the start of its run would be and leaves no agent, so it
// takes no place of the plan; an agent that exists is returned as before and
// its run is refused. B and a sponsor without a lock are not held back, and
// neither is a new name once the lock is gone.
func TestEnsureAgentLocked(t *testing.T) {
	for _, target := range []string{"user", "agents_of_user", "all_agents"} {
		t.Run(target, func(t *testing.T) {
			pool, sys, a, b := twoOrgs(t)
			svc, _, _ := limitedService(t, pool, map[uuid.UUID]int64{a.OrgID: 3})
			first, err := svc.EnsureAgent(bg, a.OrgID, a.MemberID, "claude")
			require.NoError(t, err, "positive control")
			var on *uuid.UUID
			if target != "all_agents" {
				on = &a.MemberID
			}
			a.Lock(t, pool, target, on)

			again, err := svc.EnsureAgent(bg, a.OrgID, a.MemberID, "claude")
			require.NoError(t, err, "an existing agent")
			assert.Equal(t, first.ID, again.ID)
			_, started := svc.StartRun(bg, again, "claude-code", "", nil)
			require.ErrorIs(t, started, apperr.ErrPermissionDenied)
			for _, name := range []string{"one", "two", "three"} {
				_, err = svc.EnsureAgent(bg, a.OrgID, a.MemberID, name)
				require.ErrorIs(t, err, apperr.ErrPermissionDenied)
				require.EqualError(t, err, started.Error(), "the error of the start of a run")
			}
			assert.Equal(t, []string{"claude"}, agentNames(t, sys, a.OrgID))
			assert.Len(t, events(t, sys, "agent.create"), 1)

			_, err = svc.EnsureAgent(bg, b.OrgID, b.MemberID, "one")
			require.NoError(t, err, "the lock of A is not the one of B")
			if target != "all_agents" {
				_, err = svc.EnsureAgent(bg, a.OrgID, a.OtherMemberID, "one")
				require.NoError(t, err, "another sponsor")
			}
			exec(t, sys, "UPDATE lock SET expires_at = now() - interval '1 second' WHERE org_id = $1", a.OrgID)
			_, err = svc.EnsureAgent(bg, a.OrgID, a.MemberID, "one")
			require.NoError(t, err, "the lock has expired")
		})
	}
}

// TestEnsureAgentLockedMeanwhile: a lock set while a creation waits for the
// limit refuses it too.
func TestEnsureAgentLockedMeanwhile(t *testing.T) {
	pool, sys, a, _ := twoOrgs(t)
	svc, lim, _ := limitedService(t, pool, map[uuid.UUID]int64{a.OrgID: 3})
	org := lim.For(bg, a.OrgID)
	first, err := sys.Begin(bg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Rollback(bg) })
	require.NoError(t, org.Check(bg, first, sdk.LimitActiveAgents))
	done := make(chan error, 1)
	go func() {
		_, err := svc.EnsureAgent(bg, a.OrgID, a.MemberID, "claude")
		done <- err
	}()
	login := dbtest.LoginPool(t, pool)
	require.Eventually(t, func() bool { return lockWaits(t, login) > 0 }, 10*time.Second, 5*time.Millisecond)
	a.Lock(t, pool, "user", &a.MemberID)
	require.NoError(t, first.Rollback(bg))
	require.ErrorIs(t, <-done, apperr.ErrPermissionDenied)
	assert.Empty(t, agentNames(t, sys, a.OrgID))
}
