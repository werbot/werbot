package tunnel

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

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
	support             *uuid.UUID
}

func (m *mcpToolsFake) ReportMCPTools(_ context.Context, orgID, gatewayID, resourceID uuid.UUID, tools []*gatewayv1.MCPTool, support *uuid.UUID) ([]*gatewayv1.MCPToolPin, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reports = append(m.reports, mcpReport{orgID, gatewayID, resourceID, tools, support})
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

// Without the pin store ReportMCPTools is unimplemented, without the
// refresher RefreshCredential.
func TestReportMCPToolsUnimplemented(t *testing.T) {
	b := newBenchTLS(t, nil, nil)
	g := b.instance(t, b.org, uuid.New())
	_, err := reportCall(g, uuid.NewString(), mcpTool("a"))
	wantCode(t, err, connect.CodeUnimplemented, "")
	_, err = g.client.RefreshCredential(ctx, connect.NewRequest(&gatewayv1.RefreshCredentialRequest{SessionId: uuid.NewString()}))
	wantCode(t, err, connect.CodeUnimplemented, "")
}

// Reveal gets the whole session StartSession records: the caller's
// organization and instance, the user and, for an agent, its run.
func TestRevealCarriesSession(t *testing.T) {
	b, c, g := credBench(t)
	b.f.with(func(f *fake) { f.owned, f.ownedType = true, "mcp" })
	user, resource, run := uuid.New(), uuid.New(), uuid.New()
	for _, r := range []string{run.String(), ""} {
		_, err := g.client.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: user.String(),
			ResourceId: resource.String(), ClientIp: "10.1.2.3", Kind: "stream", Target: "mcp.example:443", AgentRunId: r}))
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(c.reveals) != 2 || c.reveals[0].typ != "mcp" {
		t.Fatalf("reveals %+v", c.reveals)
	}
	a, p := c.reveals[0].start, c.reveals[1].start
	if !carries(a, g, user, resource) || a.AgentRunID == nil || *a.AgentRunID != run {
		t.Fatalf("agent session %+v", a)
	}
	if p.UserID != user || p.AgentRunID != nil {
		t.Fatalf("person session %+v", p)
	}
}

// carries reports whether s is a session of g's organization and instance
// for user and resource.
func carries(s SessionStart, g *gw, user, resource uuid.UUID) bool {
	return s.OrgID == g.OrgID && s.InstanceID == g.InstanceID && s.UserID == user && s.ResourceID == resource
}

// refreshFake answers RefreshCredential with sec, exp and err and records the calls.
type refreshFake struct {
	mu    sync.Mutex
	sec   Secret
	exp   time.Time
	err   error
	calls []credCall
}

func (r *refreshFake) RefreshCredential(_ context.Context, g Gateway, sessionID uuid.UUID) (Secret, time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, credCall{g: g, id: sessionID})
	return r.sec, r.exp, r.err
}

func refreshCall(g *gw, session string) (*gatewayv1.RefreshCredentialResponse, error) {
	res, err := g.client.RefreshCredential(ctx, connect.NewRequest(&gatewayv1.RefreshCredentialRequest{SessionId: session}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// RefreshCredential asks the refresher with the caller from the certificate
// and answers the new credential and its expiry; a refusal keeps its code
// and message; an invalid id is InvalidArgument before any call.
func TestRefreshCredentialRPC(t *testing.T) {
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	r := &refreshFake{sec: Secret{Kind: "bearer", Value: []byte("token-marker")}, exp: exp}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.Refresh = r })
	g := b.instance(t, b.org, uuid.New())
	session := uuid.New()
	res, err := refreshCall(g, session.String())
	if err != nil {
		t.Fatal(err)
	}
	if res.GetCredential().GetKind() != "bearer" || !bytes.Equal(res.GetCredential().GetValue(), []byte("token-marker")) {
		t.Fatal("credential not returned")
	}
	if !res.GetExpiresAt().AsTime().Equal(exp) {
		t.Fatalf("expires_at %v, want %v", res.GetExpiresAt().AsTime(), exp)
	}
	if len(r.calls) != 1 || !sameCaller(r.calls[0].g, g.Gateway) || r.calls[0].id != session {
		t.Fatalf("calls %+v", r.calls)
	}

	r.err = connect.NewError(connect.CodeFailedPrecondition, errors.New("credential cannot be refreshed"))
	_, err = refreshCall(g, session.String())
	wantCode(t, err, connect.CodeFailedPrecondition, "credential cannot be refreshed")
	r.err = apperr.ErrPermissionDenied
	_, err = refreshCall(g, session.String())
	wantCode(t, err, connect.CodePermissionDenied, "")
	_, err = refreshCall(g, "x")
	wantCode(t, err, connect.CodeInvalidArgument, "")
	if len(r.calls) != 3 {
		t.Fatalf("an invalid id reached the refresher: %d calls", len(r.calls))
	}
}
