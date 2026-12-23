package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// ReportMCPTools of the plain fake: a server without it.
func (*fakeControl) ReportMCPTools(context.Context, uuid.UUID, uuid.UUID, []MCPTool) ([]MCPToolPin, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, nil)
}

// RefreshCredential of the plain fake: a server without it.
func (*fakeControl) RefreshCredential(context.Context, uuid.UUID) (Secret, error) {
	return Secret{}, connect.NewError(connect.CodeUnimplemented, nil)
}

// mcpTunnel answers ReportMCPTools with the reported tools approved and
// RefreshCredential with cred, or err; it counts and records the calls.
type mcpTunnel struct {
	writeTunnel
	calls   atomic.Int32
	reports []*gatewayv1.ReportMCPToolsRequest
	refresh *gatewayv1.RefreshCredentialRequest
}

func (f *mcpTunnel) ReportMCPTools(_ context.Context, r *connect.Request[gatewayv1.ReportMCPToolsRequest]) (*connect.Response[gatewayv1.ReportMCPToolsResponse], error) {
	f.calls.Add(1)
	f.reports = append(f.reports, r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	out := &gatewayv1.ReportMCPToolsResponse{}
	for _, t := range r.Msg.GetTools() {
		out.Pins = append(out.Pins, &gatewayv1.MCPToolPin{ResourceId: r.Msg.GetResourceId(), Tool: t.GetName(), Hash: t.GetHash(), Status: "approved"})
	}
	return connect.NewResponse(out), nil
}

func (f *mcpTunnel) RefreshCredential(_ context.Context, r *connect.Request[gatewayv1.RefreshCredentialRequest]) (*connect.Response[gatewayv1.RefreshCredentialResponse], error) {
	f.calls.Add(1)
	f.refresh = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&gatewayv1.RefreshCredentialResponse{Credential: f.cred}), nil
}

func gwTool(name string, schema string) MCPTool {
	return MCPTool{Name: name, Hash: [32]byte{1, 2, 3}, Description: "d " + name, InputSchema: json.RawMessage(schema), ReadOnlyHint: true}
}

// The client reports the session resource's tools and returns their pins;
// a tool the server would refuse is left out (it gets no pin, so it stays
// hidden); the rest go in batches of at most 1000 tools that fit one tunnel
// request; an unavailable server is an error after one call.
func TestGatewayReportMCPToolsRPC(t *testing.T) {
	f := &mcpTunnel{}
	c := newWriteTunnel(t, f)
	session, res := uuid.New(), uuid.New()
	pins, err := c.ReportMCPTools(t.Context(), session, res, []MCPTool{gwTool("search", `{"type":"object"}`),
		gwTool("bad name", `{}`), gwTool("list", `[]`), gwTool("null", `null`), gwTool("big", `{}`)})
	require.NoError(t, err)
	assert.Equal(t, []MCPToolPin{{Tool: "search", Hash: [32]byte{1, 2, 3}, Status: "approved"}, {Tool: "big", Hash: [32]byte{1, 2, 3}, Status: "approved"}}, pins)
	require.Len(t, f.reports, 1)
	want := &gatewayv1.MCPTool{Name: "search", Hash: bytes.Repeat([]byte{0}, 32), Description: "d search", InputSchemaJson: `{"type":"object"}`, ReadOnlyHint: true}
	copy(want.Hash, []byte{1, 2, 3})
	assert.Equal(t, session.String(), f.reports[0].GetSessionId())
	assert.Equal(t, res.String(), f.reports[0].GetResourceId())
	assert.True(t, proto.Equal(want, f.reports[0].GetTools()[0]), "%v", f.reports[0].GetTools()[0])

	long := gwTool("long", `{}`)
	long.Description = strings.Repeat("x", 65537)
	badUTF8 := gwTool("utf8", `{}`)
	badUTF8.Description = "\xff"
	nulDesc, nulSchema := gwTool("nul", `{}`), gwTool("nulschema", `{"default":"a\u0000b"}`)
	nulDesc.Description = "a\x00b"
	_, err = c.ReportMCPTools(t.Context(), session, res, []MCPTool{long, badUTF8, nulDesc, nulSchema})
	require.NoError(t, err)
	assert.Len(t, f.reports, 1, "nothing left to report: no call")

	f.reports = nil
	pins, err = c.ReportMCPTools(t.Context(), session, res, []MCPTool{gwTool("dup", `{}`), gwTool("one", `{}`), gwTool("dup", `{"v":2}`)})
	require.NoError(t, err)
	assert.Equal(t, []MCPToolPin{{Tool: "one", Hash: [32]byte{1, 2, 3}, Status: "approved"}}, pins, "every copy of a duplicated name is left out")
	require.Len(t, f.reports, 1)
	assert.Len(t, f.reports[0].GetTools(), 1)

	f.reports = nil
	many := make([]MCPTool, 1001)
	for i := range many {
		many[i] = gwTool(fmt.Sprintf("t%d", i), `{}`)
	}
	_, err = c.ReportMCPTools(t.Context(), session, res, many)
	require.NoError(t, err)
	require.Len(t, f.reports, 2)
	assert.Len(t, f.reports[0].GetTools(), 1000)
	assert.Equal(t, session.String(), f.reports[1].GetSessionId(), "every part names the session")

	f.reports = nil
	wide := make([]MCPTool, 100)
	for i := range wide {
		wide[i] = gwTool(fmt.Sprintf("w%d", i), `{}`)
		wide[i].Description = strings.Repeat("x", 65536)
	}
	_, err = c.ReportMCPTools(t.Context(), session, res, wide)
	require.NoError(t, err)
	require.Greater(t, len(f.reports), 1, "a report over the request limit is split")
	for _, r := range f.reports {
		assert.Less(t, proto.Size(r), readLimit)
	}

	f.calls.Store(0)
	f.err = connect.NewError(connect.CodeUnavailable, errors.New("down"))
	_, err = c.ReportMCPTools(t.Context(), session, res, []MCPTool{gwTool("search", `{}`)})
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.EqualValues(t, 1, f.calls.Load(), "no retry")
}

// readLimit is the tunnel server's read limit of one message.
const readLimit = 4 << 20

func TestGatewayRefreshCredentialRPC(t *testing.T) {
	f := &mcpTunnel{}
	f.cred = &gatewayv1.Credential{Kind: "bearer", Value: []byte("tok")}
	c := newWriteTunnel(t, f)
	sid := uuid.New()
	sec, err := c.RefreshCredential(t.Context(), sid)
	require.NoError(t, err)
	if sec.Kind != "bearer" || !bytes.Equal(sec.Value, []byte("tok")) {
		t.Fatal("the refreshed credential was not returned")
	}
	assert.Equal(t, sid.String(), f.refresh.GetSessionId())

	f.cred = &gatewayv1.Credential{Kind: "bearer"}
	_, err = c.RefreshCredential(t.Context(), sid)
	require.Error(t, err, "an answer without a credential value")
	f.calls.Store(0)
	f.err = connect.NewError(connect.CodeUnavailable, errors.New("down"))
	_, err = c.RefreshCredential(t.Context(), sid)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.EqualValues(t, 1, f.calls.Load(), "no retry")
}

// mcpControl records the MCP calls of the session hooks.
type mcpControl struct {
	*fakeControl
	resource, session, reported uuid.UUID
	tools                       []MCPTool
}

func (c *mcpControl) ReportMCPTools(_ context.Context, sessionID, resourceID uuid.UUID, tools []MCPTool) ([]MCPToolPin, error) {
	c.reported, c.resource, c.tools = sessionID, resourceID, tools
	return []MCPToolPin{{Tool: "search", Status: "approved"}}, nil
}

func (c *mcpControl) RefreshCredential(_ context.Context, sessionID uuid.UUID) (Secret, error) {
	c.session = sessionID
	return Secret{Kind: "bearer", Value: []byte("new")}, nil
}

// The session hooks report with the session's resource, refresh with the
// session id and read pins from the snapshot current at the call.
func TestHooksMCP(t *testing.T) {
	res := uuid.New()
	pin := func(status string) *Policy {
		p, err := CompilePolicy(&gatewayv1.Snapshot{McpToolPins: []*gatewayv1.MCPToolPin{
			{ResourceId: res.String(), Tool: "search", Hash: bytes.Repeat([]byte{7}, 32), Status: status}}})
		require.NoError(t, err)
		return p
	}
	ctl := &mcpControl{fakeControl: &fakeControl{policy: pin("approved")}}
	p := newPipeline(ctl, Config{Metrics: metrics.NewRegistry()}, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	s := &Session{ID: uuid.New(), Kind: KindStream, User: User{ID: uuid.New()}, Resource: Resource{ID: res, Name: "jira", Type: "mcp"}}
	h := p.hooks(s)

	pins, err := h.ReportMCPTools(t.Context(), []MCPTool{gwTool("search", `{}`)})
	require.NoError(t, err)
	assert.Equal(t, []MCPToolPin{{Tool: "search", Status: "approved"}}, pins)
	assert.Equal(t, res, ctl.resource)
	assert.Equal(t, s.ID, ctl.reported)
	assert.Len(t, ctl.tools, 1)
	sec, err := h.RefreshCredential(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "bearer", sec.Kind)
	assert.Equal(t, s.ID, ctl.session)

	got, ok := h.MCPToolPin("search")
	require.True(t, ok)
	assert.Equal(t, MCPToolPin{Tool: "search", Hash: [32]byte(bytes.Repeat([]byte{7}, 32)), Status: "approved"}, got)
	ctl.setPolicy(pin("blocked"))
	got, _ = h.MCPToolPin("search")
	assert.Equal(t, "blocked", got.Status, "the snapshot current at the call")
	_, ok = h.MCPToolPin("other")
	assert.False(t, ok)
}

// CompilePolicy indexes the snapshot's pins by resource and tool; a pin with
// a bad resource id or hash is a malformed snapshot.
func TestCompileMCPToolPins(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	hash := bytes.Repeat([]byte{9}, 32)
	p, err := CompilePolicy(&gatewayv1.Snapshot{McpToolPins: []*gatewayv1.MCPToolPin{
		{ResourceId: a.String(), Tool: "search", Hash: hash, Status: "approved"},
		{ResourceId: a.String(), Tool: "create", Hash: hash, Status: "blocked"},
		{ResourceId: b.String(), Tool: "search", Hash: hash, Status: "blocked"}}})
	require.NoError(t, err)
	got, ok := p.MCPToolPin(a, "search")
	require.True(t, ok)
	assert.Equal(t, MCPToolPin{Tool: "search", Hash: [32]byte(hash), Status: "approved"}, got)
	got, _ = p.MCPToolPin(b, "search")
	assert.Equal(t, "blocked", got.Status, "pins of one tool name are per resource")
	_, ok = p.MCPToolPin(b, "create")
	assert.False(t, ok)
	_, ok = (*Policy)(nil).MCPToolPin(a, "search")
	assert.False(t, ok, "no snapshot: no pin")

	for _, bad := range []*gatewayv1.MCPToolPin{{ResourceId: "x", Tool: "t", Hash: hash}, {ResourceId: a.String(), Tool: "t", Hash: hash[:31]}} {
		_, err := CompilePolicy(&gatewayv1.Snapshot{McpToolPins: []*gatewayv1.MCPToolPin{bad}})
		require.Error(t, err)
	}
}
