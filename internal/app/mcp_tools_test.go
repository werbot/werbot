package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// MCPToolService is served for people only; ApprovePin and BlockPin need a
// fresh second factor, ListPins does not.
func TestMCPToolServiceFreshMFA(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	cl := werbotv1connect.NewMCPToolServiceClient(http.DefaultClient, r.base)
	res, hash := uuid.NewString(), hex.EncodeToString(make([]byte, 32))
	approve := func(token string) error {
		_, err := cl.ApprovePin(ctx, withBearer(&werbotv1.ApprovePinRequest{ResourceId: res, Tool: "search", Hash: hash}, token))
		return err
	}
	block := func(token string) error {
		_, err := cl.BlockPin(ctx, withBearer(&werbotv1.BlockPinRequest{ResourceId: res, Tool: "search"}, token))
		return err
	}
	run := r.runToken(t, "claude")
	assertDenied(t, approve(run), "not allowed for agent tokens", "run token")
	_, err := cl.ListPins(ctx, withBearer(&werbotv1.ListPinsRequest{ResourceId: res}, run))
	assertDenied(t, err, "not allowed for agent tokens", "run token ListPins")

	enrollTOTP(t, newMFAClients(&http.Client{Transport: headerTransport{"Authorization", "Bearer " + r.token}}, r.base))
	assertDenied(t, approve(r.token), "mfa required", "ApprovePin")
	assertDenied(t, block(r.token), "mfa required", "BlockPin")
	list, err := cl.ListPins(ctx, withBearer(&werbotv1.ListPinsRequest{ResourceId: res}, r.token))
	require.NoError(t, err, "a read needs no fresh factor")
	assert.Empty(t, list.Msg.GetPins())
}

// mcpResource creates an mcp resource of cfg in pool gw.
func (s stage4) mcpResource(ctx context.Context, t *testing.T, org uuid.UUID, name string, gw *uuid.UUID, cfg *mcpv1.Config) inventory.Resource {
	t.Helper()
	r, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: name, Type: "mcp", GatewayID: gw, Config: cfg})
	require.NoError(t, err)
	return r
}

// The pool snapshot carries the pins of its mcp resources only, a report
// through the tunnel adapter pins new tools, a decision changes the snapshot
// (and so its version), and the gateway reads the pin from the compiled one.
func TestSnapshotToolPins(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, owner := s.org(t, "owner")
	gw, _ := s.gatewayPool(ctx, t, owner)
	other, err := s.d.Gateways.Create(ctx, "other")
	require.NoError(t, err)
	jira := s.mcpResource(ctx, t, org, "jira", &gw, &mcpv1.Config{Url: "https://jira.example/mcp"})
	foreign := s.mcpResource(ctx, t, org, "wiki", &other.ID, &mcpv1.Config{Url: "https://wiki.example/mcp"})
	deps := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	sum := sha256.Sum256([]byte("v1"))
	tool := &gatewayv1.MCPTool{Name: "search", Hash: sum[:], Description: "d", InputSchemaJson: `{"type":"object"}`}
	pins, err := deps.MCPTools.ReportMCPTools(context.Background(), org, gw, jira.ID, []*gatewayv1.MCPTool{tool}, nil)
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, "approved", pins[0].GetStatus())
	_, err = deps.MCPTools.ReportMCPTools(context.Background(), org, other.ID, foreign.ID, []*gatewayv1.MCPTool{tool}, nil)
	require.NoError(t, err)

	build := func() *gatewayv1.Snapshot {
		t.Helper()
		snap, err := buildSnapshot(context.Background(), deps.Snapshots, org, gw)
		require.NoError(t, err)
		return snap
	}
	before := build()
	require.Len(t, before.GetMcpToolPins(), 1, "only the pins of the pool's resources")
	assert.Equal(t, jira.ID.String(), before.GetMcpToolPins()[0].GetResourceId())

	_, err = s.d.Inventory.DecideToolPin(ctx, principal.Principal{UserID: owner, OrgID: org, Role: "owner"}, jira.ID, "search", inventory.PinBlocked, nil, false)
	require.NoError(t, err)
	after := build()
	assert.NotEqual(t, marshalSnapshot(t, before), marshalSnapshot(t, after), "a decision changes the snapshot")

	p, err := gateway.CompilePolicy(after)
	require.NoError(t, err)
	got, ok := p.MCPToolPin(jira.ID, "search")
	require.True(t, ok)
	assert.Equal(t, gateway.MCPToolPin{Tool: "search", Hash: sum, Status: "blocked"}, got)
	_, ok = p.MCPToolPin(foreign.ID, "search")
	assert.False(t, ok)
}

// A new url of an oauth mcp resource drops the members' upstream tokens: the
// next AccessToken finds none.
func TestUpdateMCPURLDisconnects(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, owner := s.org(t, "owner")
	cfg := &mcpv1.Config{Url: "https://jira.example/mcp", AuthMode: "oauth", OauthClientId: "werbot"}
	res := s.mcpResource(ctx, t, org, "jira", nil, cfg)
	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil) // the key of stage4
	require.NoError(t, err)
	sealed, keyID, err := box.Seal([]byte("tok-marker"))
	require.NoError(t, err)
	_, err = s.sys.Exec(context.Background(), `INSERT INTO mcp_upstream_token
		(org_id, user_id, resource_id, client_id, issuer, access_ciphertext, key_id, expires_at)
		VALUES ($1, $2, $3, 'werbot', 'https://as.example', $4, $5, now() + interval '1 hour')`, org, owner, res.ID, sealed, keyID)
	require.NoError(t, err)
	u := credential.NewUpstream(s.d.Credential, mcpUpstreams{s.d.Inventory}, s.d.Policy, credential.UpstreamConfig{})
	tok, _, err := u.AccessToken(ctx, org, owner, res.ID, false)
	require.NoError(t, err)
	if tok != "tok-marker" {
		t.Fatal("the stored token was not returned")
	}

	cfg.Url = "https://other.example/mcp"
	_, err = s.d.Inventory.Update(ctx, org, inventory.UpdateInput{ID: res.ID, Name: res.Name, Config: cfg})
	require.NoError(t, err)
	_, _, err = u.AccessToken(ctx, org, owner, res.ID, false)
	assert.ErrorIs(t, err, credential.ErrUpstreamNotConnected)
}
