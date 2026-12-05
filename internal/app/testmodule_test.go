package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/internal/modules/modulestest"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/sdk"
)

// The module compat is registered for every test of this package, so the
// servers Run starts are module builds: it gates CompatService/{Get,Set} and
// /api/ee/compat/ behind saml, ticks every second on its queue (compatTicks)
// and runs the leader compat/main (compatLeads). A gateway's InitGateway
// keeps its host in compatGateway.
var (
	compatTicks, compatLeads atomic.Int64
	compatGateway            atomic.Pointer[sdk.GatewayHost]
)

const compatLeaderKey = "compat/main"

func init() {
	// werbot/ee/v1/compat.proto: CompatService{Get, Set [(werbot.ee.v1.mutating) = true]}
	if err := modulestest.Register(protoregistry.GlobalFiles, protoregistry.GlobalTypes, modulestest.File("compat", "CompatService")); err != nil {
		panic(err)
	}
	sdk.Register(sdk.Module{Name: "compat", Features: []sdk.Feature{sdk.FeatureSAML}, Init: initCompat,
		InitGateway: func(_ context.Context, h sdk.GatewayHost) error { compatGateway.Store(&h); return nil }})
}

func initCompat(ctx context.Context, h sdk.Host) error {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	})
	h.Handle("/werbot.ee.v1.CompatService/", ok)
	h.Handle("/api/ee/compat/", ok)
	h.Jobs().AddWorker("compat.job", func(context.Context, json.RawMessage) error { return nil })
	h.Jobs().AddWorker("compat.tick", func(context.Context, json.RawMessage) error { compatTicks.Add(1); return nil })
	h.Jobs().Periodic("compat.tick", time.Second, struct{}{})
	h.Leader("main").Run(ctx, func(ctx context.Context) error {
		compatLeads.Add(1)
		<-ctx.Done()
		return nil
	})
	return nil
}

// Neither binary links the test harness, the client links no server entry,
// and the production issuer keys trust no test key.
func TestRunWithOptionsOnlyInTests(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not in PATH")
	}
	deps := func(pkg string) []string {
		out, err := exec.Command(gobin, "list", "-deps", "github.com/werbot/werbot/"+pkg).CombinedOutput() //nolint:gosec // fixed binary and arguments
		require.NoError(t, err, string(out))
		return strings.Fields(string(out))
	}
	const harness, entry = "github.com/werbot/werbot/pkg/werbot/werbottest", "github.com/werbot/werbot/pkg/werbot/server"
	require.Contains(t, deps("pkg/werbot/werbottest"), harness, "control: the harness path")
	require.Contains(t, deps("test/sdkcompat"), entry, "control: the server entry path")
	server, client := deps("cmd/werbot-server"), deps("cmd/werbot")
	assert.NotContains(t, server, harness)
	assert.NotContains(t, client, harness)
	assert.NotContains(t, client, entry)
	assert.NotContains(t, license.IssuerKeys, "test")
}
