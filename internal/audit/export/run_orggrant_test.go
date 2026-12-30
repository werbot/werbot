package export

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// grantAll grants every feature to every organization.
func grantAll(context.Context, uuid.UUID, sdk.Feature) sdk.Grant {
	return sdk.Grant{Enforce: true, Configure: true}
}

// TestRunFollowsOrgGrant: a sink of an organization without the function
// delivers nothing, says why and keeps its position; the events it missed go
// out once the function is back. The sink of another organization delivers all
// along. The grant is asked while no connection of the pool is in use.
func TestRunFollowsOrgGrant(t *testing.T) {
	toA, toB := &fakeSIEM{}, &fakeSIEM{}
	a := kindEnv(t, toA.kind("siem_a", nil), toB.kind("siem_b", nil))
	b := *a // the same server, another organization
	b.org = dbtest.Org(t, a.pool)
	full := sdk.Grant{Enforce: true, Configure: true}
	grants := map[uuid.UUID]sdk.Grant{a.org: full}
	var inUse int32
	a.deps.License = func(_ context.Context, orgID uuid.UUID, _ sdk.Feature) sdk.Grant {
		inUse = max(inUse, a.pool.Stat().AcquiredConns())
		return grants[orgID]
	}
	b.deps = a.deps
	sinkA, sinkB := a.moduleSink(t, "siem_a", "native", nil), b.moduleSink(t, "siem_b", "native", nil)
	a.event(t, "member.invite")
	missed := b.event(t, "member.invite")
	before := b.state(t, sinkB)

	require.NoError(t, a.runUntil(t, sinkA, func(error) bool { return len(toA.got()) > 0 }), "positive control: A delivers")
	require.EqualError(t, Run(t.Context(), b.deps, b.org, sinkB), "feature not licensed")
	assert.Empty(t, toB.got(), "no delivery for B")
	after := b.state(t, sinkB)
	require.NotNil(t, after.LastError)
	assert.Equal(t, "feature not licensed", *after.LastError)
	assert.Equal(t, [2]any{before.CursorXID, before.CursorID}, [2]any{after.CursorXID, after.CursorID}, "the position stays")
	assert.True(t, after.Enabled)

	grants[b.org] = full
	require.NoError(t, b.runUntil(t, sinkB, func(error) bool { return len(toB.got()) > 0 }))
	assert.Equal(t, []uuid.UUID{missed}, recIDs(toB.got()[0].recs), "nothing was dropped")
	assert.Zero(t, inUse, "no transaction is open while the plan may be loaded")
}
