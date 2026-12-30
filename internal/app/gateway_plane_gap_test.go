package app

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/tunnel"
)

// TestChangeWithoutListenReachesGateway: a class rule made while the server has no
// LISTEN connection reaches the connected gateway with the next one, without another change.
func TestChangeWithoutListenReachesGateway(t *testing.T) {
	pool, _ := dbtest.New(t)
	login := dbtest.LoginPool(t, pool)
	httpAddr := freeAddr(t)
	cfg := config.Config{HTTPAddr: httpAddr, MetricsAddr: freeAddr(t), GatewayAddr: freeAddr(t), Env: "development",
		PublicURL: "http://" + httpAddr, WebEmbedded: true}
	startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	ctx, api := context.Background(), "http://"+httpAddr
	hc, _ := jarClient(t, http.DefaultTransport)
	_, err := werbotv1connect.NewAuthServiceClient(hc, api).Setup(ctx, connect.NewRequest(ownerSetup))
	require.NoError(t, err)
	gws := werbotv1connect.NewGatewayServiceClient(hc, api)
	created, err := gws.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	tok, err := gws.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: created.Msg.GetGateway().GetId()}))
	require.NoError(t, err)
	gw := enroll(t, werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, api), tok.Msg.GetToken())
	first, snaps := recvSnapshots(t, gw.client)
	require.Empty(t, first.GetClassRules())

	const listening = "FROM pg_stat_activity WHERE datname = current_database() AND query LIKE 'LISTEN \"werbot%'"
	listeners := func() (n int) {
		require.NoError(t, login.QueryRow(ctx, "SELECT count(*) "+listening).Scan(&n))
		return n
	}
	require.Equal(t, 1, listeners())
	for quiet := false; !quiet; { // the snapshots that the new gateway itself has asked for
		select {
		case <-snaps:
		case <-time.After(3 * tunnel.SnapshotDebounce):
			quiet = true
		}
	}
	_, err = login.Exec(ctx, "SELECT pg_terminate_backend(pid) "+listening)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return listeners() == 0 }, time.Second, time.Millisecond)
	_, err = werbotv1connect.NewPolicyServiceClient(hc, api).CreateClassRule(ctx, connect.NewRequest(&werbotv1.CreateClassRuleRequest{
		Pattern: "deploy*", Classes: []string{"destructive"}}))
	require.NoError(t, err)
	require.Zero(t, listeners(), "nobody has heard of the change")
	require.Eventually(t, func() bool { return listeners() == 1 }, 10*time.Second, 10*time.Millisecond)
	awaitSnapshot(t, snaps, func(s *gatewayv1.Snapshot) bool { return len(s.GetClassRules()) == 1 })
}
