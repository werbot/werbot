package app

import (
	"context"
	"log/slog"
	"net/netip"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestModuleHostPolicy: the server hands modules WERBOT_AUDIT_RETENTION and
// Host.Policy over its policy service (the inventory's resources) and its
// recorded decisions.
func TestModuleHostPolicy(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	var host sdk.Host
	mods := []sdk.Module{{Name: "policywire", Init: func(_ context.Context, h sdk.Host) error { host = h; return nil }}}
	startServe(t, config.Config{HTTPAddr: freeAddr(t), AuditRetention: 8760 * time.Hour}, pool, mods, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	assert.Equal(t, 8760*time.Hour, host.AuditRetention())

	_, err := sys.Exec(t.Context(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, started_at)
		VALUES ($1, $2, $3, $4, $5, '10.0.0.1', now() - interval '1 minute')`, f.OrgID, f.MemberID, f.ResourceID, f.GatewayID, f.InstanceID)
	require.NoError(t, err)
	sim, err := host.Policy().Simulate(t.Context(), f.OrgID, nil, time.Now().Add(-time.Hour), time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 1, sim.Evaluated, "the recorded session")

	got, err := host.Policy().Evaluate(t.Context(), f.OrgID, nil, []sdk.AccessRequest{{UserID: f.MemberID, ResourceID: f.ResourceID,
		Op: sdk.OpConnect, IP: netip.MustParseAddr("10.0.0.1")}})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.False(t, got[0].Allow, "no binding")
	assert.NotContains(t, got[0].Reasons, "resource_not_found", "the inventory's resource")
}
