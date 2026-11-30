package app

import (
	"encoding/json"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/policy"
)

// mcpCall is one mcp.call (or, with action set, another action) of the
// parity test: tool, arguments and classes.
type mcpCall struct {
	action, tool string
	args         cedar.RecordMap
	classes      []string
	agent        bool
	granted      bool
}

// TestPolicyParityMCP decides the mcp.call and mcp.connect requests of a
// person and of an agent on the server (policy.PolicySet) and on the gateway
// (CompilePolicy of the pool snapshot) from one database: Allow, Reasons,
// Obligations and Message must be equal and as expected.
func TestPolicyParityMCP(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, user := s.org(t, "owner")
	p := agentParity{parity: parity{s: s, org: org, user: user, gw: dbtest.Gateway(t, s.pool, org, "gw"),
		snaps: newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots}, agent: uuid.New(), run: uuid.New()}
	gh, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "srv", Type: "mcp", GatewayID: &p.gw,
		Config: &mcpv1.Config{Url: "https://mcp.example.com/mcp"}})
	require.NoError(t, err)
	p.srv = gh.ID
	s.bind(ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: user.String(), ResourceId: p.srv.String()})
	sel := policy.Selector{ResourceIDs: []uuid.UUID{p.srv}}
	rule := func(subjects policy.Subjects, effect string, classes ...string) {
		_, err := s.d.Policy.CreateCommandRule(ctx, org, policy.CommandRuleInput{Name: effect + uuid.NewString()[:8], Effect: effect,
			Message: "Rule " + effect, Subjects: subjects, Selector: sel, Classes: classes})
		require.NoError(t, err)
	}
	people, agents := policy.Subjects{AllUsers: true}, policy.Subjects{AllAgents: true}
	custom := func(text string) func(*policy.Snapshot) {
		return func(s *policy.Snapshot) {
			s.CustomPolicies = append(s.CustomPolicies, policy.SnapshotCustomPolicy{ID: uuid.New(), Cedar: text})
		}
	}
	argsRule := custom(`@message("Too much") forbid (principal, action == Werbot::Action::"mcp.call", resource) when { context.args has amount && context.args.amount > 100 };`)
	forceRule := custom(`forbid (principal, action == Werbot::Action::"mcp.call", resource) when { context.args has force && context.args.force == true };`)
	exactRule := custom(`@message("Exactly") forbid (principal, action == Werbot::Action::"mcp.call", resource) when { context.args has amount && context.args.amount == 1000 };`)
	toolRule := custom(`@message("No deletes") forbid (principal, action, resource) when { context.tool like "delete_*" };`)
	cases := []struct {
		name        string
		call        mcpCall
		setup       func()
		edit        func(*policy.Snapshot)
		allow       bool
		reason      string
		obligations []string
		message     string
	}{
		{name: "person any tool", call: mcpCall{tool: "get_issue", classes: []string{"opaque"}}, allow: true},
		{name: "person connect", call: mcpCall{action: "mcp.connect"}, allow: true},
		{name: "person deny", call: mcpCall{tool: "drop", classes: []string{"destructive"}}, message: "Rule deny",
			setup: func() { rule(people, "deny", "destructive") }},
		{name: "person approval", call: mcpCall{tool: "edit", classes: []string{"write"}}, obligations: []string{policy.ObligationApproval},
			message: "Rule approval", setup: func() { rule(people, "approval", "write") }},
		{name: "person approval granted", call: mcpCall{tool: "edit", classes: []string{"write"}, granted: true}, allow: true,
			setup: func() { rule(people, "approval", "write") }},
		{name: "person args over", call: mcpCall{tool: "pay", args: cedar.RecordMap{"amount": cedar.Long(101)}, classes: []string{"write"}},
			edit: argsRule, message: "Too much"},
		{name: "person args under", call: mcpCall{tool: "pay", args: cedar.RecordMap{"amount": cedar.Long(5)}, classes: []string{"write"}},
			edit: argsRule, allow: true},
		{name: "person args type error", call: mcpCall{tool: "pay", args: cedar.RecordMap{"amount": cedar.String("1000")}, classes: []string{"write"}},
			edit: argsRule},
		{name: "person bool arg", call: mcpCall{tool: "push", args: jsonArgs(t, `{"force":true}`), classes: []string{"write"}}, edit: forceRule},
		{name: "person bool arg false", call: mcpCall{tool: "push", args: jsonArgs(t, `{"force":false}`), classes: []string{"write"}},
			edit: forceRule, allow: true},
		{name: "person 1e3 is 1000", call: mcpCall{tool: "pay", args: jsonArgs(t, `{"amount":1e3}`), classes: []string{"write"}},
			edit: exactRule, message: "Exactly"},
		{name: "person 1000.0 is 1000", call: mcpCall{tool: "pay", args: jsonArgs(t, `{"amount":1000.0}`), classes: []string{"write"}},
			edit: exactRule, message: "Exactly"},
		{name: "person 1000.5 is not 1000", call: mcpCall{tool: "pay", args: jsonArgs(t, `{"amount":1000.5}`), classes: []string{"write"}},
			edit: exactRule, allow: true},
		{name: "person tool glob", call: mcpCall{tool: "delete_issue", classes: []string{"write"}}, edit: toolRule, message: "No deletes"},
		{name: "agent connect", call: mcpCall{action: "mcp.connect", agent: true}, allow: true, reason: "agent:baseline:mcp_connect"},
		{name: "agent read", call: mcpCall{tool: "get_issue", classes: []string{"read"}, agent: true}, allow: true, reason: "agent:baseline:mcp_read"},
		{name: "agent opaque", call: mcpCall{tool: "x", classes: []string{"opaque"}, agent: true}},
		{name: "agent write allowed", call: mcpCall{tool: "edit", classes: []string{"write"}, agent: true}, allow: true,
			setup: func() { rule(agents, "allow", "write") }},
		{name: "agent destructive", call: mcpCall{tool: "drop", classes: []string{"destructive"}, agent: true}, reason: "agent:baseline:dangerous"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.pool.Exec(ctx, "DELETE FROM command_rule WHERE org_id = $1", org)
			require.NoError(t, err)
			if tc.setup != nil {
				tc.setup()
			}
			ps, pol, teams := p.compiledWith(ctx, t, tc.edit)
			server, gw := p.decideCall(t, ps, pol, teams, tc.call)
			requireSame(t, server, gw, tc.name)
			assert.Equal(t, tc.allow, server.Allow, "%v", server.Reasons)
			assert.Equal(t, tc.obligations, server.Obligations)
			assert.Equal(t, tc.message, server.Message)
			if tc.reason != "" {
				assert.Contains(t, server.Reasons, tc.reason)
			}
		})
	}
}

// jsonArgs is the arguments text as the connector converts it (Ruling T2-a).
func jsonArgs(t *testing.T, text string) cedar.RecordMap {
	t.Helper()
	r, err := dbproxy.ArgsToCedar(json.RawMessage(text))
	require.NoError(t, err)
	return r.Map()
}

// decideCall decides c on srv on both sides, for the agent of p when c.agent
// is set, else for its sponsor.
func (p agentParity) decideCall(t *testing.T, ps *policy.PolicySet, pol *gateway.Policy, teams []uuid.UUID, c mcpCall) (policy.Decision, gateway.Decision) {
	t.Helper()
	r, ok := pol.Resource("srv")
	require.True(t, ok)
	action := c.action
	if action == "" {
		action = "mcp.call"
	}
	ip, args := netip.MustParseAddr("10.1.2.3"), cedar.NewRecord(c.args)
	req := gateway.AccessRequest{User: gateway.User{ID: p.user, TeamIDs: teams}, Resource: r, IP: ip, Time: monday10, Action: action,
		Kind: gateway.KindStream, Command: c.tool, Classes: c.classes, Tool: c.tool, Args: args, ApprovalGranted: c.granted}
	sreq := policy.Request{UserID: p.user, TeamIDs: teams, ResourceID: r.ID, Action: action, IP: ip, Time: monday10,
		Kind: string(gateway.KindStream), Command: c.tool, Classes: c.classes, Tool: c.tool, Args: args, ApprovalGranted: c.granted}
	if c.agent {
		req.User.Agent = &gateway.Agent{ID: p.agent, RunID: p.run, AuthAt: monday10.Add(-time.Hour)}
		sreq.AgentID, sreq.RunID = &p.agent, &p.run
	}
	return ps.Authorize(sreq), pol.Decide(req)
}
