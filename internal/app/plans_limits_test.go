package app

import (
	"context"
	"log/slog"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestServerLimitsFollowPlan: in a running server Host.Limits checks the
// limits of the plans Host.AddOrgPlans gives, each organization by its own.
func TestServerLimitsFollowPlan(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b, src := dbtest.Org(t, pool), dbtest.Org(t, pool), newPlanSource()
	src.set(a, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitGatewayPools: 1}})
	src.set(b, sdk.Plan{})
	var host sdk.Host
	mod := sdk.Module{Name: "cloud", Init: func(_ context.Context, h sdk.Host) error {
		host = h
		h.AddOrgPlans(src)
		return nil
	}}
	startServe(t, config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true}, pool, []sdk.Module{mod}, fstest.MapFS{}, slog.New(slog.DiscardHandler))

	limits := host.Limits()
	require.NoError(t, limits.Check(t.Context(), a, sdk.LimitGatewayPools), "positive control: A has room")
	dbtest.Gateway(t, pool, a, "a")
	dbtest.Gateway(t, pool, b, "b")
	require.ErrorIs(t, limits.Check(t.Context(), a, sdk.LimitGatewayPools), sdk.ErrLimitReached)
	require.NoError(t, limits.Check(t.Context(), b, sdk.LimitGatewayPools), "B has no limit")
}
