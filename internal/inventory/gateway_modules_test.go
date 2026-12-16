package inventory_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestHeartbeatModules: the server stores the heartbeat's modules sorted and
// without repeats; List returns them per instance.
func TestHeartbeatModules(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	en := e.enroll(t, e.token(t, g.ID, 0), "gw-a")

	require.NoError(t, e.gw.Heartbeat(context.Background(), en.InstanceID, "v", nil, []string{"pii", "moderation", "pii"}))
	var stored []string
	require.NoError(t, e.pool.QueryRow(context.Background(), "SELECT modules FROM gateway_instance WHERE id = $1", en.InstanceID).Scan(&stored))
	assert.Equal(t, []string{"moderation", "pii"}, stored)
	list, err := e.gw.List(e.ctx)
	require.NoError(t, err)
	require.Len(t, list[0].Instances, 1)
	assert.Equal(t, []string{"moderation", "pii"}, list[0].Instances[0].Modules)

	require.NoError(t, e.gw.Heartbeat(context.Background(), en.InstanceID, "v", nil, nil))
	list, err = e.gw.List(e.ctx)
	require.NoError(t, err)
	assert.Empty(t, list[0].Instances[0].Modules, "a heartbeat without modules clears them")
}

// TestPoolDegraded: a pool is degraded when its online instances report
// different module sets; offline instances do not count.
func TestPoolDegraded(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	set := func(id uuid.UUID, modules []string, ago string) {
		_, err := e.pool.Exec(context.Background(),
			`UPDATE gateway_instance SET modules = $2, last_seen_at = now() - $3::interval WHERE id = $1`, id, modules, ago)
		require.NoError(t, err)
	}
	degraded := func() bool {
		list, err := e.gw.List(e.ctx)
		require.NoError(t, err)
		return list[0].Degraded
	}
	a := dbtest.Instance(t, e.pool, e.org, g.ID)
	set(a, []string{"pii"}, "0s")
	assert.False(t, degraded(), "one instance")

	b := dbtest.Instance(t, e.pool, e.org, g.ID)
	set(b, []string{}, "0s")
	assert.True(t, degraded(), "online [] and [pii]")

	set(b, []string{"pii"}, "0s")
	assert.False(t, degraded(), "both [pii]")

	set(a, []string{"pii"}, "1 minute")
	set(b, []string{}, "0s")
	assert.False(t, degraded(), "offline [pii] and online []")
}

// TestGatewayRPCModules: ListGateways carries degraded and the instance modules.
func TestGatewayRPCModules(t *testing.T) {
	e := gwRPCSetup(t)
	g := e.newPool(t, "edge")
	for _, mods := range [][]string{{"pii"}, {}} {
		_, err := e.pool.Exec(context.Background(), `UPDATE gateway_instance SET modules = $2, last_seen_at = now() WHERE id = $1`,
			dbtest.Instance(t, e.pool, e.org, g.ID), mods)
		require.NoError(t, err)
	}
	list, err := e.admin.ListGateways(context.Background(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	got := list.Msg.GetGateways()[0]
	assert.True(t, got.GetDegraded())
	require.Len(t, got.GetInstances(), 2)
	assert.ElementsMatch(t, [][]string{{"pii"}, nil}, [][]string{got.GetInstances()[0].GetModules(), got.GetInstances()[1].GetModules()})
}
