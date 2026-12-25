package app

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/mcpserver"
)

// addConsole creates the gcp_console resource "gcp" bound to alice.
func (s *stack) addConsole(t *testing.T) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	cfg, err := anypb.New(&gcpconsolev1.Config{SpEntityId: "https://sp.example.test/metadata", AcsUrl: "https://sp.example.test/acs"})
	require.NoError(t, err)
	res, err := s.api.res.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{Name: "gcp", Type: "gcp_console", Config: cfg}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	_, err = s.api.acc.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: s.alice, ResourceId: id}))
	require.NoError(t, err)
	return uuid.MustParse(id)
}

// A console bound to alice beside the ssh resource srv: the snapshot of the
// only pool has srv alone and the gateway refuses the console, with a policy
// that names its action in the snapshot; werbot ls shows it without kinds and
// gateway, ssh-config leaves it out, and alice's agent does not see it.
func TestE2EKindlessResource(t *testing.T) {
	s, srv := cliStack(t)
	gcp := s.addConsole(t)
	s.customPolicy(t, "console", `forbid (principal, action == Werbot::Action::"gcp_console.connect", resource) when { context.country == "FR" };`)
	ctx := context.Background()

	snap, err := tunnelSnapshots{s: s.services(t), logger: slog.New(slog.DiscardHandler)}.Pool(ctx, &gatewayv1.Snapshot{}, s.orgID(t), s.gatewayID)
	require.NoError(t, err)
	require.Len(t, snap.GetResources(), 1)
	assert.Equal(t, srv.String(), snap.GetResources()[0].GetId())
	s.addPortResource(t, "marker", "tcp", s.target.Addr, true)
	s.resourceReady(t, "marker") // the snapshot after the console and the policy has arrived
	assert.True(t, s.allowed(t, s.key, "alice+srv"))
	assert.True(t, s.denied(t, s.key, "alice+gcp"), "the gateway does not know the console")
	got, err := s.api.res.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: gcp.String()}))
	require.NoError(t, err)
	assert.Empty(t, got.Msg.GetResource().GetGatewayId())
	assert.Equal(t, werbotv1.ResourceHealth_STATE_UNKNOWN, got.Msg.GetResource().GetHealth().GetState())
	assert.Zero(t, s.count(t, "SELECT count(*) FROM resource_health WHERE resource_id = $1", gcp))

	home, p := s.cliLogin(t, false)
	getenv := env(map[string]string{"WERBOT_HOME": home})
	var ls, cfg bytes.Buffer
	require.NoError(t, cli.Run(ctx, []string{"ls", "--json"}, getenv, &ls))
	var list struct{ Resources []map[string]any }
	require.NoError(t, json.Unmarshal(ls.Bytes(), &list))
	assert.Contains(t, list.Resources, map[string]any{"name": "gcp", "type": "gcp_console", "kinds": []any{}, "gateway": "", "access": "yes", "requestable": false})
	require.NoError(t, cli.Run(ctx, []string{"ssh-config"}, getenv, &cfg))
	assert.Contains(t, cfg.String(), "Host srv.")
	assert.NotContains(t, cfg.String(), "gcp")

	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})
	resources := func() string {
		t.Helper()
		raw, err := json.Marshal(m.call(t, "list_resources", map[string]any{}).StructuredContent)
		require.NoError(t, err)
		return string(raw)
	}
	assert.Contains(t, resources(), `"srv"`)
	assert.NotContains(t, resources(), "gcp")
}
