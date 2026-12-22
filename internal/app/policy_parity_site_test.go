package app

import (
	"cmp"
	"encoding/json"
	"log/slog"
	"maps"
	"net/netip"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/policy"
)

// siteCall is one site.query (or, with action set, another action) of the
// parity test; query are fields over a GET of /v2/account.
type siteCall struct {
	action  string
	kind    gateway.Kind // "" is http, "info" the empty kind
	classes []string
	query   map[string]any
	agent   bool
	granted bool
}

// TestPolicyParitySite decides the site.query and site.connect requests of a
// person and of an agent on the server (policy.PolicySet) and on the gateway
// (CompilePolicy of the pool snapshot) from one database: Allow, Reasons,
// Obligations and Message must be equal and as expected. The approval classes
// are those of the stored preset.
func TestPolicyParitySite(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, user := s.org(t, "owner")
	p := agentParity{parity: parity{s: s, org: org, user: user, gw: dbtest.Gateway(t, s.pool, org, "gw"),
		snaps: newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots}, agent: uuid.New(), run: uuid.New()}
	site, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "srv", Type: "site", GatewayID: &p.gw,
		Config: &sitev1.Config{Upstream: "https://cloud.example.test", Preset: "digitalocean"}})
	require.NoError(t, err)
	p.srv = site.ID
	s.bind(ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: user.String(), ResourceId: p.srv.String()})
	rule := func(subjects policy.Subjects, effect string, classes ...string) func() {
		return func() {
			_, err := s.d.Policy.CreateCommandRule(ctx, org, policy.CommandRuleInput{Name: effect + uuid.NewString()[:8], Effect: effect,
				Message: "Rule " + effect, Subjects: subjects, Selector: policy.Selector{ResourceIDs: []uuid.UUID{p.srv}}, Classes: classes})
			require.NoError(t, err)
		}
	}
	people, agents := policy.Subjects{AllUsers: true}, policy.Subjects{AllAgents: true}
	fields := func(s *policy.Snapshot) {
		s.CustomPolicies = append(s.CustomPolicies, policy.SnapshotCustomPolicy{ID: uuid.New(), Cedar: `@message("Fields") ` +
			`forbid (principal, action == Werbot::Action::"site.query", resource) when { context.path like "/v2/admin/*" && context.method != "GET" ` +
			`|| context.query_keys.contains("force") || context.content_length > 100 || context.is_websocket };`})
	}
	approval := []string{policy.ObligationApproval}
	cases := []struct {
		name        string
		call        siteCall
		setup       func()
		edit        func(*policy.Snapshot)
		allow       bool
		reason      string
		obligations []string
		message     string
	}{
		{name: "person connect", call: siteCall{action: "site.connect"}, allow: true},
		{name: "person write", call: siteCall{classes: []string{"write"}}, allow: true},
		{name: "person deny admin", call: siteCall{classes: []string{"admin"}}, setup: rule(people, "deny", "admin"), message: "Rule deny"},
		{name: "person preset approval", call: siteCall{classes: []string{"destructive"}}, reason: "preset:approval", obligations: approval},
		{name: "person preset approval granted", call: siteCall{classes: []string{"destructive"}, granted: true}, allow: true},
		{name: "person preset approval of an unreadable request", call: siteCall{classes: []string{"opaque"}}, reason: "preset:approval", obligations: approval},
		{name: "person class outside the preset", call: siteCall{classes: []string{"secrets"}}, allow: true},
		{name: "person other fields", call: siteCall{classes: []string{"read"}, query: map[string]any{"path": "/v2/admin/x"}}, edit: fields, allow: true},
		{name: "person path and method", call: siteCall{classes: []string{"write"}, query: map[string]any{"path": "/v2/admin/x", "method": "POST"}},
			edit: fields, message: "Fields"},
		{name: "person query key", call: siteCall{classes: []string{"read"}, query: map[string]any{"query_keys": []string{"a", "force"}}},
			edit: fields, message: "Fields"},
		{name: "person length", call: siteCall{classes: []string{"write"}, query: map[string]any{"content_length": int64(101)}}, edit: fields, message: "Fields"},
		{name: "person websocket", call: siteCall{classes: []string{"write"}, query: map[string]any{"is_websocket": true}}, edit: fields, message: "Fields"},
		{name: "agent http", call: siteCall{action: "site.connect", agent: true}, allow: true, reason: "agent:baseline:l3_connect"},
		{name: "agent stream", call: siteCall{action: "site.connect", kind: gateway.KindStream, agent: true}, allow: true, reason: "agent:baseline:l3_connect"},
		{name: "agent info check", call: siteCall{action: "site.connect", kind: "info", agent: true}, allow: true, reason: "agent:baseline:l3_connect"},
		{name: "agent exec", call: siteCall{action: "site.connect", kind: gateway.KindExec, agent: true}},
		{name: "agent read", call: siteCall{classes: []string{"read"}, agent: true}, allow: true, reason: "agent:baseline:l3_read"},
		{name: "agent without classes", call: siteCall{agent: true}},
		{name: "agent write", call: siteCall{classes: []string{"write"}, agent: true}},
		{name: "agent admin", call: siteCall{classes: []string{"admin"}, agent: true}},
		{name: "agent opaque", call: siteCall{classes: []string{"opaque"}, agent: true}},
		{name: "agent secrets", call: siteCall{classes: []string{"secrets"}, agent: true}, reason: "agent:baseline:dangerous"},
		{name: "agent destructive granted", call: siteCall{classes: []string{"destructive"}, agent: true, granted: true}, reason: "agent:baseline:dangerous"},
		{name: "agent approval", call: siteCall{classes: []string{"write"}, agent: true}, setup: rule(agents, "approval", "write"),
			obligations: approval, message: "Rule approval"},
		{name: "agent path and method", call: siteCall{classes: []string{"read"}, query: map[string]any{"path": "/v2/admin/x", "method": "POST"}, agent: true},
			edit: fields, message: "Fields"},
		{name: "unknown field", call: siteCall{classes: []string{"read"}, query: map[string]any{"cookie": "x"}}, reason: "error:query_context"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.pool.Exec(ctx, "DELETE FROM command_rule WHERE org_id = $1", org)
			require.NoError(t, err)
			if tc.setup != nil {
				tc.setup()
			}
			ps, pol, teams := p.compiledWith(ctx, t, tc.edit)
			server, gw := p.decideSite(t, ps, pol, teams, tc.call)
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

// decideSite decides c on srv on both sides, for the agent of p when c.agent
// is set, else for its sponsor.
func (p agentParity) decideSite(t *testing.T, ps *policy.PolicySet, pol *gateway.Policy, teams []uuid.UUID, c siteCall) (policy.Decision, gateway.Decision) {
	t.Helper()
	r, ok := pol.Resource("srv")
	require.True(t, ok)
	kind := cmp.Or(c.kind, gateway.KindHTTP)
	if kind == "info" {
		kind = ""
	}
	req := gateway.AccessRequest{User: gateway.User{ID: p.user, TeamIDs: teams}, Resource: r, IP: netip.MustParseAddr("10.1.2.3"), Time: monday10,
		Action: c.action, Kind: kind, ApprovalGranted: c.granted}
	if c.action == "" {
		req.Action, req.Command, req.Classes = "site.query", "GET /v2/account", c.classes
		req.Query = map[string]any{"method": "GET", "host": "cloud.example.test", "path": "/v2/account", "raw_path": "/v2/account", "content_length": int64(-1)}
		maps.Copy(req.Query, c.query)
	}
	sreq := policy.Request{UserID: p.user, TeamIDs: teams, ResourceID: r.ID, Action: req.Action, IP: req.IP, Time: monday10,
		Kind: string(kind), Command: req.Command, Classes: req.Classes, Query: req.Query, ApprovalGranted: c.granted}
	if c.agent {
		req.User.Agent = &gateway.Agent{ID: p.agent, RunID: p.run, AuthAt: monday10.Add(-time.Hour)}
		sreq.AgentID, sreq.RunID = &p.agent, &p.run
	}
	return ps.Authorize(sreq), pol.Decide(req)
}

// The snapshot of the tunnel gives every resource the approval classes of
// its preset, none without one.
func TestSnapshotApprovalClasses(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, _ := s.org(t, "owner")
	want := map[string][]string{"digitalocean": {"destructive", "opaque"}, "hetzner": {"destructive", "secrets", "opaque"}, "grafana": {}, "": {}}
	ids := map[uuid.UUID]string{}
	for preset := range want {
		r, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "s" + preset, Type: "site",
			Config: &sitev1.Config{Upstream: "https://app.example.test", Preset: preset}})
		require.NoError(t, err)
		ids[r.ID] = preset
	}
	pg, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "pg", Type: "postgres",
		Config: &postgresv1.Config{Host: "db.internal", Username: "app", Database: "app"}})
	require.NoError(t, err)
	ids[pg.ID] = "" // another type has no preset
	snap, err := s.d.Policy.Snapshot(ctx, org)
	require.NoError(t, err)
	for _, r := range snap.Resources {
		assert.Equal(t, ids[r.ID], r.Preset)
	}
	out, err := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots.Org(ctx, org)
	require.NoError(t, err)
	var ents cedar.EntityMap
	require.NoError(t, json.Unmarshal(out.GetEntitiesJson(), &ents))
	for id, preset := range ids {
		got, ok := ents[cedar.NewEntityUID("Werbot::Resource", cedar.String(id.String()))].Attributes.Get("approval_classes")
		require.True(t, ok, preset)
		classes := []string{}
		for v := range got.(cedar.Set).All() {
			classes = append(classes, string(v.(cedar.String)))
		}
		assert.ElementsMatch(t, want[preset], classes, preset)
	}
}
