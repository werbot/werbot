package inventory_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	_ "github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// pinEnv is an organization with a pool serving one mcp resource.
type pinEnv struct {
	gwEnv
	edge inventory.Gateway
	res  inventory.Resource
}

func pinSetup(t *testing.T) pinEnv {
	t.Helper()
	e := gwSetup(t)
	pool := e.newPool(t, "edge")
	return pinEnv{e, pool, e.mcpResource(t, "jira", &pool.ID)}
}

func (e gwEnv) mcpResource(t *testing.T, name string, gatewayID *uuid.UUID) inventory.Resource {
	t.Helper()
	r, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: name, Type: "mcp", GatewayID: gatewayID,
		Config: &mcpv1.Config{Url: "https://" + name + ".example/mcp"}})
	require.NoError(t, err)
	return r
}

// tool is a report of name whose version is v.
func tool(name, v string, readOnly bool) inventory.ToolReport {
	sum := sha256.Sum256([]byte(name + v))
	return inventory.ToolReport{Name: name, Hash: sum[:], Description: "desc " + v,
		InputSchema: json.RawMessage(`{"type":"object","v":"` + v + `"}`), ReadOnlyHint: readOnly}
}

func (e pinEnv) report(t *testing.T, tools ...inventory.ToolReport) []inventory.ToolPin {
	t.Helper()
	pins, err := e.svc.ReportMCPTools(context.Background(), e.org, e.edge.ID, e.res.ID, tools, nil)
	require.NoError(t, err)
	return pins
}

func (e pinEnv) pin(t *testing.T, name string) inventory.ToolPin {
	t.Helper()
	pins, err := e.svc.ListToolPins(e.ctx, e.org, e.res.ID)
	require.NoError(t, err)
	for _, p := range pins {
		if p.Tool == name {
			return p
		}
	}
	t.Fatalf("no pin of %s", name)
	return inventory.ToolPin{}
}

func (e pinEnv) audits(t *testing.T, action string) int {
	t.Helper()
	return e.count(t, "SELECT count(*) FROM audit_event WHERE action = $1 AND target_id = $2", action, e.res.ID.String())
}

func TestReportMCPToolsNew(t *testing.T) {
	e := pinSetup(t)
	a, b := tool("search", "1", true), tool("create", "1", false)
	pins := e.report(t, a, b)
	require.Len(t, pins, 2)
	for i, want := range []inventory.ToolReport{a, b} {
		assert.Equal(t, inventory.ToolPin{ResourceID: e.res.ID, Tool: want.Name, Hash: want.Hash, Status: inventory.PinApproved}, pins[i])
	}
	p := e.pin(t, "search")
	assert.Equal(t, inventory.PinApproved, p.Status)
	assert.False(t, p.FirstSeenAt.IsZero())
	assert.True(t, p.ReadOnlyHint)
	assert.Equal(t, "desc 1", p.Description)
	assert.JSONEq(t, string(a.InputSchema), string(p.InputSchema))
	assert.Nil(t, p.ChangedAt)
	assert.False(t, e.pin(t, "create").ReadOnlyHint)
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE action LIKE 'mcp.tool.%'"), "a new tool is not audited")
}

func TestReportMCPToolsChanged(t *testing.T) {
	e := pinSetup(t)
	old, next := tool("search", "1", false), tool("search", "2", true)
	e.report(t, old)
	pins := e.report(t, next)
	require.Equal(t, []inventory.ToolPin{{ResourceID: e.res.ID, Tool: "search", Hash: next.Hash, Status: inventory.PinBlocked}}, pins)
	p := e.pin(t, "search")
	assert.Equal(t, inventory.PinBlocked, p.Status)
	assert.Equal(t, next.Hash, p.Hash)
	assert.Equal(t, "desc 2", p.Description)
	assert.True(t, p.ReadOnlyHint)
	assert.NotNil(t, p.ChangedAt)
	assert.Nil(t, p.DecidedBy)
	assert.Nil(t, p.DecidedAt)

	var kind, data string
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT actor_kind, data::text FROM audit_event WHERE action = 'mcp.tool.changed' AND target_type = 'resource' AND target_id = $1",
		e.res.ID.String()).Scan(&kind, &data))
	assert.Equal(t, "gateway", kind)
	assert.JSONEq(t, `{"tool":"search","old_hash":"`+hex.EncodeToString(old.Hash)+`","new_hash":"`+hex.EncodeToString(next.Hash)+`"}`, data)

	pins = e.report(t, next)
	assert.Equal(t, inventory.PinBlocked, pins[0].Status, "the same hash keeps a blocked pin blocked")
	assert.Equal(t, 1, e.audits(t, "mcp.tool.changed"), "the same new hash again is no second change")
}

// A report names only a resource of the caller's organization and pool, of type mcp.
func TestReportMCPToolsForeignPool(t *testing.T) {
	e := pinSetup(t)
	other := e.newPool(t, "other")
	foreign := e.mcpResource(t, "elsewhere", &other.ID)
	sshRes, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "web", Type: "ssh", Config: sshCfg("h"), GatewayID: &e.edge.ID})
	require.NoError(t, err)
	otherCtx, otherOrg := e.otherOrg(t)
	g, err := e.gw.Create(otherCtx, "edge")
	require.NoError(t, err)

	bg := context.Background()
	for name, call := range map[string]func() error{
		"another pool": func() error { _, err := e.svc.ReportMCPTools(bg, e.org, e.edge.ID, foreign.ID, nil, nil); return err },
		"type ssh":     func() error { _, err := e.svc.ReportMCPTools(bg, e.org, e.edge.ID, sshRes.ID, nil, nil); return err },
		"another org":  func() error { _, err := e.svc.ReportMCPTools(bg, otherOrg, g.ID, e.res.ID, nil, nil); return err },
		"unknown":      func() error { _, err := e.svc.ReportMCPTools(bg, e.org, e.edge.ID, uuid.New(), nil, nil); return err },
	} {
		assert.ErrorIs(t, call(), apperr.ErrPermissionDenied, name)
	}
	assert.Zero(t, e.count(t, "SELECT count(*) FROM mcp_tool_pin"))
}

// concurrently runs n reports of tools at once.
func (e pinEnv) concurrently(t *testing.T, n int, tools ...inventory.ToolReport) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			_, errs[i] = e.svc.ReportMCPTools(context.Background(), e.org, e.edge.ID, e.res.ID, tools, nil)
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
}

func TestReportMCPToolsConcurrent(t *testing.T) {
	e := pinSetup(t)
	e.report(t, tool("search", "1", false))
	e.concurrently(t, 8, tool("search", "2", false))
	assert.Equal(t, 1, e.audits(t, "mcp.tool.changed"))
	assert.Equal(t, inventory.PinBlocked, e.pin(t, "search").Status)
}

// Each round reports a new tool from 8 reports at once; the rounds after the
// first run on warm pool connections, so the reports overlap.
func TestReportMCPToolsConcurrentNew(t *testing.T) {
	e := pinSetup(t)
	for i := range 10 {
		name := fmt.Sprintf("tool%d", i)
		e.concurrently(t, 8, tool(name, "1", false))
		assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM mcp_tool_pin WHERE tool = $1", name))
		assert.Equal(t, inventory.PinApproved, e.pin(t, name).Status)
	}
}

func (e pinEnv) decide(ctx context.Context, tool, status string, hash []byte) (inventory.ToolPin, error) {
	p, _ := principal.From(ctx)
	return e.svc.DecideToolPin(ctx, p, e.res.ID, tool, status, hash, false)
}

func TestDecideToolPin(t *testing.T) {
	e := pinSetup(t)
	e.report(t, tool("search", "1", false))
	next := tool("search", "2", false)
	e.report(t, next)

	p, err := e.decide(e.ctx, "search", inventory.PinApproved, next.Hash)
	require.NoError(t, err)
	assert.Equal(t, inventory.PinApproved, p.Status)
	require.NotNil(t, p.DecidedBy)
	assert.Equal(t, e.owner, *p.DecidedBy)
	assert.NotNil(t, p.DecidedAt)
	assert.Equal(t, inventory.PinApproved, e.pin(t, "search").Status)
	var data string
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT data::text FROM audit_event WHERE action = 'mcp.tool.approve' AND target_id = $1 AND actor_user_id = $2",
		e.res.ID.String(), e.owner).Scan(&data))
	assert.JSONEq(t, `{"tool":"search","hash":"`+hex.EncodeToString(next.Hash)+`"}`, data)

	p, err = e.decide(e.ctx, "search", inventory.PinBlocked, nil)
	require.NoError(t, err)
	assert.Equal(t, inventory.PinBlocked, p.Status)
	assert.Equal(t, 1, e.audits(t, "mcp.tool.block"))

	_, err = e.decide(e.ctx, "unknown", inventory.PinBlocked, nil)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	otherCtx, _ := e.otherOrg(t)
	_, err = e.decide(otherCtx, "search", inventory.PinBlocked, nil)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a pin of another organization")
	member := principal.Principal{UserID: e.owner, OrgID: e.org, Role: "member"}
	_, err = e.svc.DecideToolPin(principal.With(context.Background(), member), member, e.res.ID, "search", inventory.PinApproved, next.Hash, false)
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)
	_, err = e.decide(e.ctx, "search", "maybe", nil)
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)
}

// Approving a version the admin did not see is refused unchanged and unaudited.
func TestApprovePinHashMismatch(t *testing.T) {
	e := pinSetup(t)
	shown := tool("search", "1", false)
	e.report(t, shown)
	e.report(t, tool("search", "2", false))
	e.report(t, tool("search", "3", false))
	for _, hash := range [][]byte{shown.Hash, nil} {
		_, err := e.decide(e.ctx, "search", inventory.PinApproved, hash)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		assert.ErrorContains(t, err, "tool changed since it was shown")
	}
	assert.Equal(t, inventory.PinBlocked, e.pin(t, "search").Status)
	assert.Zero(t, e.audits(t, "mcp.tool.approve"))
}

// The snapshot carries only the pins of the pool's resources, by resource and
// tool; the agent list only approved pins of the organization.
func TestSnapshotToolPins(t *testing.T) {
	e := pinSetup(t)
	other := e.newPool(t, "other")
	foreign := e.mcpResource(t, "elsewhere", &other.ID)
	_, err := e.svc.ReportMCPTools(context.Background(), e.org, other.ID, foreign.ID, []inventory.ToolReport{tool("x", "1", false)}, nil)
	require.NoError(t, err)
	e.report(t, tool("b", "1", false), tool("a", "1", false))
	e.report(t, tool("b", "2", false))

	pins, err := e.svc.SnapshotToolPins(context.Background(), e.org, e.edge.ID)
	require.NoError(t, err)
	got := make([]string, len(pins))
	for i, p := range pins {
		assert.Equal(t, e.res.ID, p.ResourceID)
		got[i] = p.Tool + ":" + p.Status
	}
	assert.Equal(t, []string{"a:approved", "b:blocked"}, got)

	approved, err := e.svc.ApprovedToolPins(context.Background(), e.org)
	require.NoError(t, err)
	got = got[:0]
	for _, p := range approved {
		got = append(got, p.Tool)
		assert.NotEmpty(t, p.Description)
	}
	assert.ElementsMatch(t, []string{"a", "x"}, got)
}

// A report naming one tool twice is refused whole: no pin, no audit.
func TestReportMCPToolsDuplicateName(t *testing.T) {
	e := pinSetup(t)
	_, err := e.svc.ReportMCPTools(context.Background(), e.org, e.edge.ID, e.res.ID,
		[]inventory.ToolReport{tool("search", "1", false), tool("create", "1", false), tool("search", "2", false)}, nil)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "duplicate tool name")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM mcp_tool_pin"))
	assert.Zero(t, e.audits(t, "mcp.tool.changed"))
}
