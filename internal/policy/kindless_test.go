package policy

import (
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	_ "github.com/werbot/werbot/internal/connector/azure_portal" // types without kinds
	_ "github.com/werbot/werbot/internal/connector/gcp_console"
)

var consoleResID = uuid.MustParse("019a0000-0000-7000-8000-0000000000f3")

// consoleSnap is agentSnap with a console of type typ bound to alice, an MFA
// rule on it and the custom policies.
func consoleSnap(typ string, custom ...string) Snapshot {
	s := agentSnap()
	s.Resources = append(s.Resources, SnapshotResource{ID: consoleResID, Name: "cloud", Type: typ})
	s.Bindings[0].ResourceIDs = []uuid.UUID{resID, consoleResID}
	for _, text := range custom {
		s.CustomPolicies = append(s.CustomPolicies, SnapshotCustomPolicy{ID: uuid.New(), Cedar: text})
	}
	return s
}

// consoleReq is alice opening the console of type typ.
func consoleReq(typ string) Request {
	r := req("10.1.2.3", "DE", "")
	r.ResourceID, r.Action = consoleResID, typ+".connect"
	return r
}

var consoleTypes = []string{"azure_portal", "gcp_console"}

func TestConsoleTypesRegistered(t *testing.T) {
	var s schema.Schema
	require.NoError(t, s.UnmarshalCedar([]byte(Schema())))
	res, err := s.Resolve()
	require.NoError(t, err)
	for _, typ := range consoleTypes {
		ty, ok := connector.Lookup(typ)
		require.True(t, ok, typ)
		assert.Empty(t, ty.Kinds, typ)
		assert.Contains(t, res.Actions, cedar.NewEntityUID("Werbot::Action", cedar.String(typ+".connect")))
	}
}

// Policies that name a console action compile, match the schema and leave
// the decisions on other resources alone.
func TestConsolePolicyCompiles(t *testing.T) {
	var s schema.Schema
	require.NoError(t, s.UnmarshalCedar([]byte(Schema())))
	res, err := s.Resolve()
	require.NoError(t, err)
	v := validate.New(res)
	for _, typ := range consoleTypes {
		snap := consoleSnap(typ, `forbid (principal, action == Werbot::Action::"`+typ+`.connect", resource) when { context.country == "FR" };`)
		snap.MFARules = []SnapshotMFARule{{ID: uuid.New(), Subjects: Subjects{AllUsers: true}, ResourceIDs: []uuid.UUID{consoleResID},
			MaxAgeSeconds: 300, Strength: "any"}}
		ps, text, err := Compile(snap)
		require.NoError(t, err, typ)
		list, err := cedar.NewPolicyListFromBytes("werbot.cedar", []byte(text))
		require.NoError(t, err)
		for _, p := range list {
			assert.NoError(t, v.Policy(typ, (*ast.Policy)(p.AST())), "%s", p.MarshalCedar())
		}

		r := consoleReq(typ)
		r.MFAAgeSeconds, r.MFAMethod = 60, "totp"
		assert.True(t, ps.Authorize(r).Allow, typ)
		r.MFAAgeSeconds = NoMFA
		d := ps.Authorize(r)
		assert.False(t, d.Allow, typ)
		assert.Equal(t, []string{ObligationMFA}, d.Obligations, "the rule names the console action")
		r.MFAAgeSeconds, r.Country = 60, "FR"
		assert.False(t, ps.Authorize(r).Allow, typ)
		assert.True(t, ps.Authorize(req("10.1.2.3", "FR", "")).Allow, "the ssh resource is not touched")
	}
}

// An older gateway parses the text without knowing the console types: here a
// text with an action no type has. It compiles and matches nothing.
func TestUnknownActionTextMatchesNothing(t *testing.T) {
	policies, err := parse(compileText(t, agentSnap()) +
		`@id("unknown") forbid (principal, action in [Werbot::Action::"nosuch_console.connect"], resource);`)
	require.NoError(t, err)
	s := agentSnap()
	entities := resourceEntities(s.Resources)
	agentEntities(entities, s.Agents)
	ps := newPolicySet(policies, entities)
	assert.True(t, ps.Authorize(req("10.1.2.3", "DE", "")).Allow)
	assert.True(t, ps.Authorize(agentReq("read")).Allow)
}

// The agent baseline has no permit for a console, whatever the session kind
// asked for, though its sponsor may open it; a custom permit is the only way.
func TestAgentBaselineHasNoConsolePermit(t *testing.T) {
	for _, typ := range consoleTypes {
		snap := consoleSnap(typ)
		text := compileText(t, snap)
		assert.NotContains(t, text, typ, "no built-in policy names the type")
		require.True(t, authorize(t, snap, consoleReq(typ)).Allow, "the sponsor")
		require.True(t, authorize(t, snap, agentReq("read")).Allow, "the agent on the ssh resource")
		permit := consoleSnap(typ, `permit (principal is Werbot::Agent, action == Werbot::Action::"`+typ+`.connect", resource);`)
		for _, kind := range []string{"", "exec", "stream", "http", "datagram", "terminal"} {
			r := asAgent(consoleReq(typ), agent1ID, userID)
			r.Kind = kind
			assert.False(t, authorize(t, snap, r).Allow, "%s, kind %q", typ, kind)
			assert.Equal(t, kind != "terminal", authorize(t, permit, r).Allow, "%s, kind %q, a custom permit", typ, kind)
		}
	}
}

// A person's list has the console, the list of the person's agent has not.
func TestAccessibleResourcesConsole(t *testing.T) {
	e, a1 := agentSetup(t)
	site := e.siteResource(t, "")
	console := e.resource(t, e.org)
	e.res[e.org][len(e.res[e.org])-1].Type = "gcp_console"
	e.bind(e.org, e.owner, console)

	ids, err := e.svc.AccessibleResources(e.ctx, e.org, e.owner, ip10, time.Time{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{site, console}, ids)
	agent, err := e.svc.AgentResources(e.ctx, e.org, a1, ip10, time.Time{})
	require.NoError(t, err)
	assert.Contains(t, agent, site)
	assert.NotContains(t, agent, console)
}
