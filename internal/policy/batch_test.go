package policy

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// countedResources counts the snapshot loads: each reads the resources once.
type countedResources struct {
	fakeResources
	loads *atomic.Int32
}

func (c countedResources) PolicyResources(ctx context.Context, orgID uuid.UUID) ([]SnapshotResource, error) {
	c.loads.Add(1)
	return c.fakeResources.PolicyResources(ctx, orgID)
}

// AuthorizeBatch decides each request as Authorize on the compiled snapshot
// does, an agent's in two passes, from one load and one compile.
func TestAuthorizeBatch(t *testing.T) {
	e, a1 := agentSetup(t)
	loads := &atomic.Int32{}
	e.svc.deps.Resources = countedResources{e.res, loads}
	r1, r2 := e.resource(t, e.org), e.resource(t, e.org)
	e.bind(e.org, e.owner, r1)
	reqs := []Request{
		{UserID: e.owner, ResourceID: r1, Action: "ssh.connect", IP: ip10},
		{UserID: e.owner, ResourceID: r2, Action: "ssh.connect", IP: ip10},
		{UserID: e.owner, AgentID: &a1, ResourceID: r1, Action: "ssh.exec", Kind: "exec", Classes: []string{"write"}, IP: ip10},
	}

	got, err := e.svc.AuthorizeBatch(e.ctx, e.org, reqs)
	require.NoError(t, err)
	assert.Equal(t, int32(1), loads.Load(), "one snapshot for the batch")
	snap, err := e.svc.Snapshot(e.ctx, e.org)
	require.NoError(t, err)
	ps, _, err := Compile(snap)
	require.NoError(t, err)
	require.Len(t, got, 3)
	for i, r := range reqs {
		assert.Equal(t, ps.Authorize(r), got[i], "request %d", i)
	}
	assert.True(t, got[0].Allow)
	assert.False(t, got[1].Allow, "no binding")
	assert.False(t, got[2].Allow, "the agent pass denies a write")

	_, err = e.svc.AuthorizeBatch(e.ctx, e.org, append(reqs, Request{UserID: e.owner, ResourceID: r1,
		Action: "ssh.connect", IP: netip.MustParseAddr("10.9.9.9")}))
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument, "one client ip per batch")
	got, err = e.svc.AuthorizeBatch(e.ctx, e.org, nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}
