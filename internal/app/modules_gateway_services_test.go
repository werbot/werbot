package app

import (
	"errors"
	"net"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// TestEmbeddedGatewayModuleDial: the module host of the embedded gateway
// dials (DialTarget, DialSSH) through the session dialer, which refuses
// the server's own host, DialSSH only ssh resources of the snapshot, and its
// single instance owns every key.
func TestEmbeddedGatewayModuleDial(t *testing.T) {
	_, dbURL := dbtest.New(t)
	compatGateway.Store(nil)
	r := startLicensed(t, dbURL, "--with-gateway")
	hc := ownerOf(t, r.api)
	local := localPool(t, werbotv1connect.NewGatewayServiceClient(hc, r.api), 1, 30*time.Second)
	gh := compatGateway.Load()
	require.NotNil(t, gh, "the embedded gateway runs InitGateway")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	require.Eventually(t, func() bool {
		_, err := (*gh).DialTarget(t.Context(), "tcp", ln.Addr().String())
		return !errors.Is(err, gateway.ErrNotReady)
	}, 30*time.Second, 50*time.Millisecond, "the pipeline is bound")
	_, err = (*gh).DialTarget(t.Context(), "tcp", ln.Addr().String())
	require.ErrorIs(t, err, gateway.ErrTargetNotAllowed, "loopback is the server's own host")
	require.Eventually(t, func() bool { return (*gh).Owner(uuid.New()) }, 30*time.Second, 50*time.Millisecond)
	_, ok := (*gh).Resource(uuid.New())
	assert.False(t, ok)

	// DialSSH goes through the same dialer: a resource on loopback is refused.
	port := uint32(ln.Addr().(*net.TCPAddr).Port) //nolint:gosec // a listener port
	resources := werbotv1connect.NewResourceServiceClient(hc, r.api)
	inSnapshot := func(name, typ string, cfg proto.Message) sdkgw.Resource {
		t.Helper()
		a, err := anypb.New(cfg)
		require.NoError(t, err)
		created, err := resources.CreateResource(t.Context(), connect.NewRequest(
			&werbotv1.CreateResourceRequest{Name: name, Type: typ, GatewayId: local.GetId(), Config: a}))
		require.NoError(t, err)
		id := uuid.MustParse(created.Msg.GetResource().GetId())
		var res sdkgw.Resource
		require.Eventually(t, func() bool { res, ok = (*gh).Resource(id); return ok }, 30*time.Second, 50*time.Millisecond, "in the snapshot")
		return res
	}
	sec := sdkgw.Secret{Kind: "password", Value: []byte("pw")}
	res := inSnapshot("loop", "ssh", &sshv1.Config{Host: "127.0.0.1", Port: port, Login: "root"})
	res.Config, err = protojson.Marshal(&sshv1.Config{Host: "203.0.113.1", Login: "root"})
	require.NoError(t, err)
	_, err = (*gh).DialSSH(t.Context(), res, sec)
	require.ErrorIs(t, err, gateway.ErrTargetNotAllowed, "the snapshot's config, not the one the module passed")

	// A resource of another type is not an ssh target.
	pg := inSnapshot("pg", "postgres", &postgresv1.Config{Host: "127.0.0.1", Port: port, Database: "app", Username: "app", Sslmode: "disable"})
	_, err = (*gh).DialSSH(t.Context(), pg, sec)
	require.ErrorIs(t, err, sdk.ErrNotFound)
}
