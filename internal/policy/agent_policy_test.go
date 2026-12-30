package policy

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// An AgentPolicy decides everything on one state: what TestCommandAgent and AgentResources
// said when it was read.
func TestAgentPolicyIsOneState(t *testing.T) {
	e, a1 := agentSetup(t)
	var loads atomic.Int32
	e.svc.deps.Resources = countedResources{e.res, &loads}
	bound, unbound := e.resource(t, e.org), e.resource(t, e.org)
	e.bind(e.org, e.owner, bound)
	orgB := dbtest.Org(t, e.pool)
	other := e.resource(t, orgB)

	list, err := e.svc.AgentResources(e.ctx, e.org, a1, ip10, time.Time{})
	require.NoError(t, err)
	want := map[string]CommandResult{}
	for _, command := range []string{"ls", "touch /tmp/x", "rm -rf /"} {
		want[command], err = e.svc.TestCommandAgent(e.ctx, e.org, a1, bound, command, "", ip10, time.Time{})
		require.NoError(t, err)
	}

	loads.Store(0)
	pol, err := e.svc.AgentPolicy(e.ctx, e.org, a1, ip10, time.Time{})
	require.NoError(t, err)
	_, err = e.svc.CreateCustomPolicy(e.ctx, e.org, customInput("all", forbidAll)) // after it was read
	require.NoError(t, err)
	for _, id := range []uuid.UUID{bound, unbound, other, uuid.New()} {
		_, listed := list[id]
		assert.Equal(t, listed, pol.Reaches(id))
	}
	for command, w := range want {
		got, err := pol.TestCommand(e.ctx, bound, command)
		require.NoError(t, err)
		assert.Equal(t, w, got, command)
	}
	_, err = pol.TestCommand(e.ctx, other, "ls")
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.EqualValues(t, 1, loads.Load(), "read once for all of them")

	pol, err = e.svc.AgentPolicy(e.ctx, e.org, a1, ip10, time.Time{})
	require.NoError(t, err)
	assert.False(t, pol.Reaches(bound), "the next one has the new rule")
	_, err = e.svc.AgentPolicy(e.ctx, e.org, uuid.New(), ip10, time.Time{})
	require.ErrorIs(t, err, apperr.ErrNotFound, "an unknown agent")
}
