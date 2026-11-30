package tunnel

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// mcpToolsFake records the reports it gets and answers pins or err.
type mcpToolsFake struct {
	mu      sync.Mutex
	err     error
	reports []mcpReport
}

type mcpReport struct {
	org, pool, resource uuid.UUID
	tools               []*gatewayv1.MCPTool
}

func (m *mcpToolsFake) ReportMCPTools(_ context.Context, orgID, gatewayID, resourceID uuid.UUID, tools []*gatewayv1.MCPTool) ([]*gatewayv1.MCPToolPin, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reports = append(m.reports, mcpReport{orgID, gatewayID, resourceID, tools})
	out := make([]*gatewayv1.MCPToolPin, len(tools))
	for i, t := range tools {
		out[i] = &gatewayv1.MCPToolPin{ResourceId: resourceID.String(), Tool: t.GetName(), Hash: t.GetHash(), Status: "approved"}
	}
	return out, m.err
}

func (m *mcpToolsFake) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.reports)
}

func mcpTool(name string) *gatewayv1.MCPTool {
	return &gatewayv1.MCPTool{Name: name, Hash: bytes.Repeat([]byte{1}, 32), Description: "d", InputSchemaJson: `{"type":"object"}`}
}

func reportCall(g *gw, resource string, tools ...*gatewayv1.MCPTool) (*gatewayv1.ReportMCPToolsResponse, error) {
	res, err := g.client.ReportMCPTools(ctx, connect.NewRequest(&gatewayv1.ReportMCPToolsRequest{ResourceId: resource, Tools: tools}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// The caller's organization and pool come from its certificate; the pins
// come back as the store answers; its refusal keeps its code.
func TestReportMCPTools(t *testing.T) {
	m := &mcpToolsFake{}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.MCPTools = m })
	g := b.instance(t, b.org, uuid.New())
	res := uuid.New()
	got, err := reportCall(g, res.String(), mcpTool("search"), mcpTool("create"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetPins()) != 2 || got.GetPins()[1].GetTool() != "create" || got.GetPins()[1].GetStatus() != "approved" {
		t.Fatalf("pins = %v", got.GetPins())
	}
	r := m.reports[0]
	if r.org != g.OrgID || r.pool != g.ID || r.resource != res || len(r.tools) != 2 || !proto.Equal(r.tools[0], mcpTool("search")) {
		t.Fatalf("report = %+v", r)
	}
	m.err = apperr.ErrPermissionDenied
	_, err = reportCall(g, res.String(), mcpTool("search"))
	wantCode(t, err, connect.CodePermissionDenied, "")
}

func TestReportMCPToolsRPCLimits(t *testing.T) {
	m := &mcpToolsFake{}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.MCPTools = m })
	g := b.instance(t, b.org, uuid.New())
	res := uuid.NewString()
	many := make([]*gatewayv1.MCPTool, 1001)
	for i := range many {
		many[i] = mcpTool("t")
	}
	long, shortHash, list, null, name := mcpTool("a"), mcpTool("a"), mcpTool("a"), mcpTool("a"), mcpTool("a b")
	long.Description = strings.Repeat("x", 65537)
	shortHash.Hash = shortHash.Hash[:31]
	list.InputSchemaJson = "[]"
	null.InputSchemaJson = "null"
	for what, tools := range map[string][]*gatewayv1.MCPTool{"1001 tools": many, "description": {long}, "hash": {shortHash},
		"schema array": {list}, "schema null": {null}, "name": {name}} {
		_, err := reportCall(g, res, tools...)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("%s: err = %v, want InvalidArgument", what, err)
		}
	}
	_, err := reportCall(g, "x", mcpTool("a"))
	wantCode(t, err, connect.CodeInvalidArgument, "")
	if m.count() != 0 {
		t.Fatal("an invalid report reached the store")
	}
}

// Without the pin store the RPC is unimplemented; RefreshCredential is until stage 22 task 5.
func TestReportMCPToolsUnimplemented(t *testing.T) {
	b := newBenchTLS(t, nil, nil)
	g := b.instance(t, b.org, uuid.New())
	_, err := reportCall(g, uuid.NewString(), mcpTool("a"))
	wantCode(t, err, connect.CodeUnimplemented, "")
	_, err = g.client.RefreshCredential(ctx, connect.NewRequest(&gatewayv1.RefreshCredentialRequest{SessionId: uuid.NewString()}))
	wantCode(t, err, connect.CodeUnimplemented, "")
}
