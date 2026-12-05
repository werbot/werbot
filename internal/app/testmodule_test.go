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

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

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
	registerCompatProto()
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

// registerCompatProto adds werbot/ee/v1/compat.proto to the global
// registries: the option werbot.ee.v1.mutating and
// CompatService{Get, Set [(werbot.ee.v1.mutating) = true]}.
func registerCompatProto() {
	setOpts := &descriptorpb.MethodOptions{}
	setOpts.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 51001, protowire.VarintType), 1))
	method := func(name string, opts *descriptorpb.MethodOptions) *descriptorpb.MethodDescriptorProto {
		return &descriptorpb.MethodDescriptorProto{Name: proto.String(name), InputType: proto.String(".werbot.ee.v1.M"),
			OutputType: proto.String(".werbot.ee.v1.M"), Options: opts}
	}
	fd, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("werbot/ee/v1/compat.proto"), Package: proto.String("werbot.ee.v1"), Syntax: proto.String("proto3"),
		Dependency:  []string{"google/protobuf/descriptor.proto"},
		MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("M")}},
		Extension: []*descriptorpb.FieldDescriptorProto{{
			Name: proto.String("mutating"), Number: proto.Int32(51001), Extendee: proto.String(".google.protobuf.MethodOptions"),
			Type: descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			JsonName: proto.String("mutating"),
		}},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: proto.String("CompatService"),
			Method: []*descriptorpb.MethodDescriptorProto{method("Get", nil), method("Set", setOpts)}}},
	}, protoregistry.GlobalFiles)
	if err == nil {
		err = protoregistry.GlobalFiles.RegisterFile(fd)
	}
	if err == nil {
		err = protoregistry.GlobalTypes.RegisterExtension(dynamicpb.NewExtensionType(fd.Extensions().Get(0)))
	}
	if err != nil {
		panic(err)
	}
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
