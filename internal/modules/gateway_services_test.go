package modules

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// TestGatewayHostServices: before the gateway serves, the module services
// of the host are not ready (Credential, DialTarget), know no resource
// (Resource, DialSSH) and let every instance own every key.
func TestGatewayHostServices(t *testing.T) {
	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()
	var h sdk.GatewayHost
	m := sdk.Module{Name: "m", Init: noopInit, InitGateway: func(_ context.Context, gh sdk.GatewayHost) error { h = gh; return nil }}
	_, err := InitGateway(t.Context(), []sdk.Module{m}, gateway.NewLicenses(), gateway.NewRuntime(reg, log), log, reg)
	require.NoError(t, err)

	id := uuid.New()
	_, ok := h.Resource(id)
	assert.False(t, ok)
	_, _, err = h.Credential(t.Context(), id, "admin")
	require.ErrorIs(t, err, gateway.ErrNotReady)
	_, err = h.DialTarget(t.Context(), "tcp", "192.0.2.1:22")
	require.ErrorIs(t, err, gateway.ErrNotReady)
	_, err = h.DialSSH(t.Context(), sdkgw.Resource{ID: id, Type: "ssh"}, sdkgw.Secret{Kind: "password", Value: []byte("pw")})
	require.ErrorIs(t, err, sdk.ErrNotFound, "only a resource of the snapshot")
	assert.True(t, h.Owner(id))
}
