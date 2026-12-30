package app

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"testing/fstest"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// serve hands WERBOT_WEB_URL, not the API address, to the relay url of a pool.
func TestServeGatewayRelayURLUsesWebURL(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t), Env: "development", WebEmbedded: true,
		PublicURL: "http://api.werbot.test", WebURL: "https://ui.werbot.test"}
	startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	hc, _ := jarClient(t, http.DefaultTransport)
	base := "http://" + cfg.HTTPAddr
	ctx := context.Background()
	_, err := werbotv1connect.NewAuthServiceClient(hc, base).Setup(ctx, connect.NewRequest(ownerSetup))
	require.NoError(t, err)
	gws := werbotv1connect.NewGatewayServiceClient(hc, base)

	res, err := gws.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	created := res.Msg.GetGateway()
	assert.True(t, created.GetRelay())
	assert.Equal(t, "wss://ui.werbot.test/v1/ssh/"+created.GetId(), created.GetRelayUrl())
	list, err := gws.ListGateways(ctx, connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetGateways(), 1)
	assert.Equal(t, created.GetRelayUrl(), list.Msg.GetGateways()[0].GetRelayUrl())
}
