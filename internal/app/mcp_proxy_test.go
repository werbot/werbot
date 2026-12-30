package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
)

// toolReport is a reported tool of version v with an object schema.
func toolReport(name, v string, readOnly bool) inventory.ToolReport {
	sum := sha256.Sum256([]byte(name + v))
	return inventory.ToolReport{Name: name, Hash: sum[:], Description: name + " " + v,
		InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnlyHint: readOnly}
}

// An agent lists the approved tools of the mcp resources its sponsor may
// reach that a call without arguments may run or ask an approval for, by
// resource and name; a blocked pin, an unbound resource and a locked agent
// list nothing.
func TestListProxyTools(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, owner := s.org(t, "owner")
	gw, _ := s.gatewayPool(ctx, t, owner)
	jira := s.mcpResource(ctx, t, org, "jira", &gw, &mcpv1.Config{Url: "https://jira.example/mcp", TrustAnnotations: true})
	github := s.mcpResource(ctx, t, org, "github", &gw, &mcpv1.Config{Url: "https://github.example/mcp",
		ToolClasses: []*mcpv1.ToolClassRule{{Pattern: "*", Classes: []string{"read"}}}})
	wiki := s.mcpResource(ctx, t, org, "wiki", &gw, &mcpv1.Config{Url: "https://wiki.example/mcp", TrustAnnotations: true})
	for _, r := range []inventory.Resource{jira, github} {
		s.bind(ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: owner.String(), ResourceId: r.ID.String()})
	}
	report := func(r inventory.Resource, tools ...inventory.ToolReport) {
		_, err := s.d.Inventory.ReportMCPTools(ctx, org, gw, r.ID, tools, nil)
		require.NoError(t, err)
	}
	report(jira, toolReport("get_issue", "v1", true), toolReport("delete_issue", "v1", false), toolReport("export", "v1", true))
	report(jira, toolReport("export", "v2", true)) // changed: blocked
	report(github, toolReport("search", "v1", false))
	report(wiki, toolReport("search", "v1", true))
	agent := dbtest.Agent(t, s.pool, org, owner, "claude")
	run := dbtest.AgentRun(t, s.pool, org, agent, 10, 4)
	p := principal.Principal{UserID: owner, OrgID: org, Role: "owner", AgentID: &agent, RunID: &run}
	list := func() []agentic.ProxyTool {
		got, err := proxyTools{s.d.Inventory, s.d.Policy}.ListProxyTools(fromClient(ctx, "10.0.0.1:1234"), p)
		require.NoError(t, err)
		return got
	}
	schema := json.RawMessage(`{"type": "object"}`)

	assert.Equal(t, []agentic.ProxyTool{
		{Resource: "github", Name: "search", Description: "search v1", InputSchema: schema, Classes: []string{"read"}},
		{Resource: "jira", Name: "get_issue", Description: "get_issue v1", InputSchema: schema, Classes: []string{"read"}},
	}, list(), "opaque delete_issue is not allowed, export is blocked, wiki is not bound")

	_, err := s.d.Policy.CreateCommandRule(ctx, org, policy.CommandRuleInput{Name: "jira writes", Subjects: policy.Subjects{AllAgents: true},
		Selector: policy.Selector{ResourceIDs: []uuid.UUID{jira.ID}}, Classes: []string{"opaque"}, Effect: "approval"})
	require.NoError(t, err)
	got := list()
	require.Len(t, got, 3)
	assert.Equal(t, agentic.ProxyTool{Resource: "jira", Name: "delete_issue", Description: "delete_issue v1", InputSchema: schema,
		Classes: []string{"opaque"}, RequiresApproval: true}, got[1])
	assert.False(t, got[2].RequiresApproval)

	_, err = s.d.Policy.CreateCustomPolicy(ctx, org, policy.CustomPolicyInput{Name: "no github sessions", Enabled: true,
		Cedar: `forbid (principal, action == Werbot::Action::"mcp.connect", resource == Werbot::Resource::"` + github.ID.String() + `");`})
	require.NoError(t, err)
	got = list()
	require.Len(t, got, 2, "a resource the agent may not connect to lists no tools")
	assert.Equal(t, "jira", got[0].Resource)

	_, err = s.sys.Exec(ctx, "INSERT INTO lock (org_id, target_type, target_id, reason) VALUES ($1, 'agent', $2, 'test')", org, agent)
	require.NoError(t, err)
	assert.Empty(t, list(), "a locked agent lists nothing")
}

// ListProxyTools is a run token's procedure: a person's browser session and
// CLI token are PermissionDenied "agent token required".
func TestListProxyToolsAgentOnly(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	require.True(t, agentic.AgentProcedures[werbotv1connect.AgentServiceListProxyToolsProcedure])
	_, err := r.agents().ListProxyTools(ctx, connect.NewRequest(&werbotv1.ListProxyToolsRequest{}))
	assertDenied(t, err, "agent token required", "cookie")
	cl := werbotv1connect.NewAgentServiceClient(http.DefaultClient, r.base)
	_, err = cl.ListProxyTools(ctx, withBearer(&werbotv1.ListProxyToolsRequest{}, r.token))
	assertDenied(t, err, "agent token required", "bearer")
	res, err := cl.ListProxyTools(ctx, withBearer(&werbotv1.ListProxyToolsRequest{}, r.runToken(t, "claude")))
	require.NoError(t, err)
	assert.Empty(t, res.Msg.GetTools())
}

// The remote tools reach ListProxyTools in process: validated, then the
// handler, which asks for a run principal.
func TestRemoteAgentsListProxyTools(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	api := remoteAPI(s.d, slog.New(slog.DiscardHandler))
	_, err := api.Agents.ListProxyTools(context.Background(), connect.NewRequest(&werbotv1.ListProxyToolsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connectCode(err))
	f := dbtest.Seed(t, s.pool)
	_, err = api.Agents.ListProxyTools(principal.With(context.Background(), f.Principal(f.MemberID)),
		connect.NewRequest(&werbotv1.ListProxyToolsRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connectCode(err))
}
