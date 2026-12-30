package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// The module calls is registered for every test of this package: its
// server answers calls.echo (dynamic_db_users) with the payload and keeps
// the caller in callsCaller; a gateway's InitGateway keeps its host in
// callsGateway.
var (
	callsGateway atomic.Pointer[sdk.GatewayHost]
	callsCaller  atomic.Pointer[sdk.GatewayCaller]
)

func init() {
	sdk.Register(sdk.Module{Name: "calls", Features: []sdk.Feature{sdk.FeatureDynamicDBUsers},
		Init: func(_ context.Context, h sdk.Host) error {
			h.HandleGatewayCall("calls.echo", func(_ context.Context, gw sdk.GatewayCaller, req []byte) ([]byte, error) {
				callsCaller.Store(&gw)
				return req, nil
			})
			return nil
		},
		InitGateway: func(_ context.Context, h sdk.GatewayHost) error { callsGateway.Store(&h); return nil }})
}

// TestModuleCallEmbedded: a module on the embedded gateway calls its server
// handler through the tunnel; the handler gets the organization, pool and
// instance of the gateway's certificate. Without the license the call is
// refused and the handler never runs.
func TestModuleCallEmbedded(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	callsGateway.Store(nil)
	callsCaller.Store(nil)
	r := startLicensed(t, dbURL, "--with-gateway")
	hc := ownerOf(t, r.api)
	local := localPool(t, werbotv1connect.NewGatewayServiceClient(hc, r.api), 1, 30*time.Second)
	gh := callsGateway.Load()
	require.NotNil(t, gh, "the embedded gateway runs InitGateway")
	call := func() ([]byte, error) { return (*gh).Call(context.Background(), "calls.echo", []byte("ping")) }

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := call()
		assert.Equal(c, connect.CodePermissionDenied, connect.CodeOf(err))
	}, licenseWait, 50*time.Millisecond, "not licensed: refused once the tunnel is up")
	assert.Nil(t, callsCaller.Load(), "the handler never ran")

	_, err := werbotv1connect.NewLicenseServiceClient(hc, r.api).SetLicense(context.Background(), connect.NewRequest(&werbotv1.SetLicenseRequest{
		Token: signLicense(t, pool, []string{string(sdk.FeatureDynamicDBUsers)}, time.Now().AddDate(1, 0, 0))}))
	require.NoError(t, err)
	var out []byte
	require.Eventually(t, func() bool { out, err = call(); return err == nil }, licenseWait, 50*time.Millisecond)
	assert.Equal(t, "ping", string(out))

	var org, instance uuid.UUID
	require.NoError(t, sys.QueryRow(context.Background(), "SELECT org_id, id FROM gateway_instance WHERE gateway_id = $1",
		local.GetId()).Scan(&org, &instance))
	assert.Equal(t, sdk.GatewayCaller{OrgID: org, PoolID: uuid.MustParse(local.GetId()), InstanceID: instance}, *callsCaller.Load())
}
