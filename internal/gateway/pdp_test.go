package gateway

import (
	"net/netip"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryProfile(t *testing.T) {
	m := newIDs("u1", "pg")
	query := func(p *Policy) AccessRequest {
		r, ok := p.Resource("pg")
		require.True(t, ok)
		return AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: netip.MustParseAddr("10.1.2.3"), Action: "postgres.query", Kind: KindStream}
	}
	for name, tc := range map[string]struct {
		policies string
		want     QueryProfile
	}{
		"binding only": {`permit (principal, action, resource);`, QueryProfile{}},
		"command rule": {`permit (principal, action, resource);
@id("command:r1")
forbid (principal, action == Werbot::Action::"postgres.query", resource) when { context.classes.containsAny(["write"]) };`,
			QueryProfile{Rules: true}},
		"approval rule": {`permit (principal, action, resource);
@id("command:r2")
@obligation("approval")
forbid (principal, action == Werbot::Action::"postgres.query", resource) when { context.classes.containsAny(["destructive"]) } unless { context.approval_granted };`,
			QueryProfile{Rules: true}},
		"no query permit": {`permit (principal, action == Werbot::Action::"postgres.connect", resource);`, QueryProfile{Rules: true}},
		"custom cedar":    {"@id(\"custom:p1:0\")\npermit (principal, action, resource);", QueryProfile{Rules: true, TextDependent: true}},
		"custom on the query action": {`permit (principal, action, resource);
@id("custom:p1:0")
forbid (principal, action == Werbot::Action::"postgres.query", resource) when { context.command like "*x*" };`,
			QueryProfile{Rules: true, TextDependent: true}},
		"custom in a set with the query action": {`permit (principal, action, resource);
@id("custom:p1:0")
forbid (principal, action in [Werbot::Action::"mcp.call", Werbot::Action::"postgres.query"], resource) when { context.tables.contains("t") };`,
			QueryProfile{Rules: true, TextDependent: true}},
		"custom in the query action": {`permit (principal, action, resource);
@id("custom:p1:0")
forbid (principal, action in Werbot::Action::"postgres.query", resource);`,
			QueryProfile{Rules: true, TextDependent: true}},
		"custom on other actions only": {`permit (principal, action, resource);
@id("custom:p1:0")
forbid (principal, action == Werbot::Action::"mcp.call", resource) when { context.tool like "*delete*" };
@id("custom:p1:1")
forbid (principal, action in [Werbot::Action::"mcp.call", Werbot::Action::"redis.query"], resource) when { context.command like "*x*" };
@id("custom:p1:2")
forbid (principal, action in Werbot::Action::"mysql.query", resource);`,
			QueryProfile{}},
		"custom on other actions with a query rule": {`permit (principal, action, resource);
@id("command:r1")
forbid (principal, action == Werbot::Action::"postgres.query", resource) when { context.classes.containsAny(["write"]) };
@id("custom:p1:0")
forbid (principal, action == Werbot::Action::"mcp.call", resource);`,
			QueryProfile{Rules: true}},
	} {
		p := compileTest(t, m, tc.policies, nil, res{"pg", "pg", "postgres"})
		assert.Equal(t, tc.want, p.QueryProfile(query(p)), name)
	}
	assert.Equal(t, QueryProfile{Rules: true}, (*Policy)(nil).QueryProfile(AccessRequest{}), "no snapshot fails closed")
}

// The probe carries every class, so a rule on admin alone gives the subject
// rules, and so do approval classes of the resource (preset:approval); a
// resource without them keeps none.
func TestQueryProfileIncludesAdmin(t *testing.T) {
	m := newIDs("u1", "pg")
	const permit = `permit (principal, action, resource);`
	const admin = permit + `
@id("command:r1")
forbid (principal, action == Werbot::Action::"postgres.query", resource) when { context.classes.containsAny(["admin"]) };`
	const preset = permit + `
@id("preset:approval")
@obligation("approval")
forbid (principal, action in [Werbot::Action::"postgres.query"], resource)
when { resource has approval_classes && context.classes.containsAny(resource.approval_classes) } unless { context.approval_granted };`
	for _, tc := range []struct {
		name, policies string
		approval       []string
		want           bool
	}{
		{"no rule", permit, nil, false}, {"deny admin", admin, nil, true},
		{"no approval classes", preset, nil, false}, {"approval classes", preset, []string{"admin"}, true},
	} {
		p := compileTest(t, m, tc.policies, nil, res{"pg", "pg", "postgres"})
		uid := cedar.NewEntityUID("Werbot::Resource", cedar.String(m["pg"].String()))
		p.entities[uid] = cedar.Entity{UID: uid, Attributes: cedar.NewRecord(cedar.RecordMap{"type": cedar.String("postgres"), "approval_classes": stringSet(tc.approval)})}
		r, ok := p.Resource("pg")
		require.True(t, ok)
		q := AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: netip.MustParseAddr("10.1.2.3"), Action: "postgres.query", Kind: KindStream}
		assert.Equal(t, QueryProfile{Rules: tc.want}, p.QueryProfile(q), tc.name)
	}
}

// An "in" scope reaches the ancestors of the action: when the snapshot
// entities give the query action parents, a custom policy "in" any action
// may apply to it.
func TestQueryProfileActionGroups(t *testing.T) {
	m := newIDs("u1", "pg")
	for _, scope := range []string{`Werbot::Action::"db"`, `[Werbot::Action::"db"]`} {
		p := compileTest(t, m, `permit (principal, action, resource);
@id("custom:p1:0")
forbid (principal, action in `+scope+`, resource) when { context.command like "*x*" };`, nil, res{"pg", "pg", "postgres"})
		r, ok := p.Resource("pg")
		require.True(t, ok)
		q := AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: netip.MustParseAddr("10.1.2.3"), Action: "postgres.query", Kind: KindStream}
		assert.Equal(t, QueryProfile{}, p.QueryProfile(q), "no action entities: in is equality, %s", scope)

		uid := cedar.NewEntityUID("Werbot::Action", "postgres.query")
		p.entities[uid] = cedar.Entity{UID: uid, Parents: cedar.NewEntityUIDSet(cedar.NewEntityUID("Werbot::Action", "db"))}
		assert.Equal(t, QueryProfile{Rules: true, TextDependent: true}, p.QueryProfile(q), "a grouped action fails closed, %s", scope)
		q.Command = "x"
		assert.False(t, p.Decide(q).Allow, "the group policy applies to the query action, %s", scope)
	}
}

// A scope the reader does not know counts as all actions (fail closed).
func TestScopeFromJSON(t *testing.T) {
	pg := cedar.NewEntityUID("Werbot::Action", "postgres.query")
	for name, tc := range map[string]struct {
		json string
		want actionScope
	}{
		"in, one entity":          {`{"action":{"op":"in","entity":{"type":"Werbot::Action","id":"postgres.query"}}}`, actionScope{in: true, actions: []cedar.EntityUID{pg}}},
		"in, entities":            {`{"action":{"op":"in","entities":[{"type":"Werbot::Action","id":"postgres.query"}]}}`, actionScope{in: true, actions: []cedar.EntityUID{pg}}},
		"in, empty set":           {`{"action":{"op":"in","entities":[]}}`, actionScope{in: true}},
		"in, unknown key":         {`{"action":{"op":"in","set":[{"type":"Werbot::Action","id":"mcp.call"}]}}`, actionScope{all: true}},
		"eq without an entity":    {`{"action":{"op":"=="}}`, actionScope{all: true}},
		"unknown op":              {`{"action":{"op":"like","entity":{"type":"Werbot::Action","id":"mcp.call"}}}`, actionScope{all: true}},
		"not json":                {`{`, actionScope{all: true}},
		"a field of a wrong type": {`{"action":{"op":"in","entities":[{"type":"Werbot::Action","id":"mcp.call"}],"entity":5}}`, actionScope{all: true}},
	} {
		assert.Equal(t, tc.want, scopeFromJSON([]byte(tc.json)), name)
	}
}
