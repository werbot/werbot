package policy

import (
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/werbot/werbot/internal/connector/site" // a type agents reach with the primary credential
)

var siteResID = uuid.MustParse("019a0000-0000-7000-8000-0000000000f2")

// siteSnap is agentSnap(rules...) with the site resource "cloud" bound to
// alice too; approval are its approval classes.
func siteSnap(approval []string, rules ...SnapshotCommandRule) Snapshot {
	s := agentSnap(rules...)
	s.Resources = append(s.Resources, SnapshotResource{ID: siteResID, Name: "cloud", Type: "site", ApprovalClasses: approval})
	s.Bindings[0].ResourceIDs = []uuid.UUID{resID, siteResID}
	return s
}

// siteRule is a command rule of alice on cloud.
func siteRule(id uuid.UUID, effect string, classes ...string) SnapshotCommandRule {
	r := userRule(id, effect, "", classes...)
	r.ResourceIDs = []uuid.UUID{siteResID}
	return r
}

// siteReq is a site.query of alice on cloud.
func siteReq(classes ...string) Request {
	r := req("10.1.2.3", "DE", "")
	r.ResourceID, r.Action, r.Kind, r.Command, r.Classes = siteResID, "site.query", "http", "GET /", classes
	return r
}

// agentSite is siteReq made by agent a1 of alice in run 1.
func agentSite(classes ...string) Request {
	r := asAgent(siteReq(classes...), agent1ID, userID)
	r.Kind = "http"
	return r
}

// siteConnect is the site.connect of agent a1 of alice to cloud.
func siteConnect(kind string) Request {
	r := agentSite()
	r.Action, r.Kind, r.Command, r.Port = "site.connect", kind, "", 443
	return r
}

func granted(r Request) Request {
	r.ApprovalGranted = true
	return r
}

func TestSchemaSiteQuery(t *testing.T) {
	var s schema.Schema
	require.NoError(t, s.UnmarshalCedar([]byte(Schema())))
	res, err := s.Resolve()
	require.NoError(t, err)
	fields := func(action string) resolved.RecordType {
		a, ok := res.Actions[cedar.NewEntityUID("Werbot::Action", cedar.String(action))]
		require.True(t, ok, action)
		return a.AppliesTo.Context
	}
	set := resolved.SetType{Element: resolved.StringType{}}
	for name, typ := range map[cedar.String]resolved.IsType{"method": resolved.StringType{}, "host": resolved.StringType{},
		"path": resolved.StringType{}, "raw_path": resolved.StringType{}, "content_type": resolved.StringType{},
		"grpc_method": resolved.StringType{}, "query_keys": set, "content_length": resolved.LongType{}, "is_websocket": resolved.BoolType{}} {
		assert.Equal(t, typ, fields("site.query")[name].Type, name)
		assert.NotContains(t, fields("site.connect"), name)
		assert.NotContains(t, fields("ssh.exec"), name)
	}
	classes := res.Entities["Werbot::Resource"].Shape["approval_classes"]
	assert.Equal(t, set, classes.Type)
	assert.False(t, classes.Optional, "every resource entity carries it")
}

// policyText is the compiled policy id of text; "" when there is none.
func policyText(t *testing.T, text, id string) string {
	t.Helper()
	ps, err := parse(text)
	require.NoError(t, err)
	p := ps.Get(cedar.PolicyID(id))
	if p == nil {
		return ""
	}
	return string(p.MarshalCedar())
}

func TestCompileL3Baseline(t *testing.T) {
	text := compileText(t, siteSnap(nil))
	connect, read := policyText(t, text, "agent:baseline:l3_connect"), policyText(t, text, "agent:baseline:l3_read")
	assert.Contains(t, connect, `Werbot::Action::"site.connect"`)
	assert.NotContains(t, connect, "postgres")
	assert.Contains(t, read, `Werbot::Action::"site.query"`)
	assert.NotContains(t, read, "postgres")
	for id, action := range map[string]string{"db_connect": "postgres.connect", "db_read": "postgres.query", "db_readonly": "postgres.query"} {
		db := policyText(t, text, "agent:baseline:"+id)
		assert.Contains(t, db, action, id)
		assert.NotContains(t, db, "site.", id)
	}
	approval := policyText(t, text, "preset:approval")
	assert.Contains(t, approval, "site.query")
	assert.Contains(t, approval, "postgres.query")
	assert.NotContains(t, approval, "site.connect")
}

func TestSiteQueryDecisions(t *testing.T) {
	t.Run("person", func(t *testing.T) {
		for _, c := range []string{"read", "write", "admin"} {
			assert.True(t, authorize(t, siteSnap(nil), siteReq(c)).Allow, c)
		}
		d := authorize(t, siteSnap(nil, siteRule(denyID, "deny", "admin")), siteReq("admin"))
		assert.False(t, d.Allow)
		assert.Equal(t, []string{"command:" + denyID.String()}, d.Reasons)
	})
	t.Run("preset approval", func(t *testing.T) {
		s := siteSnap([]string{"destructive"})
		assert.True(t, authorize(t, s, siteReq("write")).Allow, "a class outside the list")
		d := authorize(t, s, siteReq("destructive", "write"))
		assert.False(t, d.Allow)
		assert.Equal(t, []string{"preset:approval"}, d.Reasons)
		assert.Equal(t, []string{ObligationApproval}, d.Obligations)
		assert.True(t, authorize(t, s, granted(siteReq("destructive"))).Allow)
		assert.True(t, authorize(t, siteSnap(nil), siteReq("destructive")).Allow, "no preset, no approval")
		assert.True(t, authorize(t, dbSnap(false), queryReq("destructive")).Allow, "a database has no approval classes")
	})
	t.Run("agent", func(t *testing.T) {
		s := siteSnap([]string{"destructive", "secrets"})
		d := authorize(t, s, agentSite("read"))
		assert.True(t, d.Allow, "%v", d.Reasons)
		assert.Contains(t, d.Reasons, "agent:baseline:l3_read")
		d = authorize(t, s, agentSite())
		assert.False(t, d.Allow, "a request without classes is no read")
		assert.Empty(t, d.Obligations)
		for _, c := range []string{"admin", "write", "secrets", "destructive", "opaque", "privilege", "egress"} {
			for _, r := range []Request{agentSite(c), agentSite(c, "read"), granted(agentSite(c))} {
				d := authorize(t, s, r)
				assert.False(t, d.Allow, c)
				assert.Empty(t, d.Obligations, c)
			}
		}
	})
	t.Run("agent with its own rule", func(t *testing.T) {
		rule := siteRule(apprID, "approval", "write", "destructive")
		rule.Subjects = Subjects{AllAgents: true}
		s := siteSnap([]string{"destructive"}, rule)
		d := authorize(t, s, agentSite("write"))
		assert.Equal(t, []string{ObligationApproval}, d.Obligations)
		assert.True(t, authorize(t, s, granted(agentSite("write"))).Allow)
		d = authorize(t, s, granted(agentSite("destructive")))
		assert.False(t, d.Allow, "an approval never lifts a dangerous class")
		assert.Contains(t, d.Reasons, "agent:baseline:dangerous")
	})
	t.Run("preset approval of an agent", func(t *testing.T) {
		rule := siteRule(allowID, "allow", "write")
		rule.Subjects = Subjects{AllAgents: true}
		require.True(t, authorize(t, siteSnap(nil, rule), agentSite("write")).Allow, "its own rule without approval classes")
		ps, _, err := Compile(siteSnap([]string{"write"}, rule))
		require.NoError(t, err)
		r := agentSite("write")
		// The sponsor pass asks for the approval too, so the agent pass is checked alone as well.
		for name, d := range map[string]Decision{"both passes": ps.Authorize(r), "agent pass": ps.decidePass(r, agentUID(agent1ID))} {
			assert.False(t, d.Allow, name)
			assert.Contains(t, d.Reasons, "preset:approval", name)
			assert.Equal(t, []string{ObligationApproval}, d.Obligations, name)
		}
		assert.True(t, ps.Authorize(granted(r)).Allow)
	})
}

// An agent opens a site over http or a stream; the resource info check
// before a stream has no kind yet.
func TestL3ConnectInfoCheck(t *testing.T) {
	s := siteSnap(nil)
	for _, kind := range []string{"http", "stream", ""} {
		d := authorize(t, s, siteConnect(kind))
		assert.True(t, d.Allow, "%q: %v", kind, d.Reasons)
		assert.Contains(t, d.Reasons, "agent:baseline:l3_connect", kind)
	}
	for _, kind := range []string{"exec", "terminal", "datagram"} {
		assert.False(t, authorize(t, s, siteConnect(kind)).Allow, kind)
	}
	s.Bindings[0].ResourceIDs = []uuid.UUID{resID}
	assert.False(t, authorize(t, s, siteConnect("http")).Allow, "the sponsor has no binding")
}

// An entity without approval_classes asks for no approval and is no
// evaluation error, which would deny every query.
func TestPresetApprovalWithoutAttribute(t *testing.T) {
	ps, _, err := Compile(siteSnap([]string{"destructive"}))
	require.NoError(t, err)
	require.Equal(t, []string{ObligationApproval}, ps.Authorize(siteReq("destructive")).Obligations)
	uid := cedar.NewEntityUID("Werbot::Resource", cedar.String(siteResID.String()))
	e := ps.entities[uid]
	e.Attributes = cedar.NewRecord(cedar.RecordMap{"name": cedar.String("cloud"), "type": cedar.String("site")})
	ps.entities[uid] = e
	d := ps.Authorize(siteReq("destructive"))
	assert.True(t, d.Allow, "%v", d.Reasons)
	assert.Equal(t, []string{"binding:" + bindID.String()}, d.Reasons)
}

func TestCustomHTTPContext(t *testing.T) {
	const admin = `forbid (principal, action == Werbot::Action::"site.query", resource) when { context.path like "/api/admin/*" && context.method != "GET" };`
	require.NoError(t, ValidateCustom(admin))
	s := siteSnap(nil)
	s.CustomPolicies = []SnapshotCustomPolicy{{ID: customID, Cedar: admin}}
	for who, r := range map[string]Request{"person": siteReq("read"), "agent": agentSite("read")} {
		r.Query = map[string]any{"method": "GET", "path": "/api/admin/users"}
		d := authorize(t, s, r)
		assert.True(t, d.Allow, "%s: %v", who, d.Reasons)
		r.Query = map[string]any{"method": "POST", "path": "/api/admin/users"}
		d = authorize(t, s, r)
		assert.False(t, d.Allow, who)
		assert.Contains(t, d.Reasons, "custom:"+customID.String()+":0", who)
		r.Query = nil
		assert.True(t, authorize(t, s, r).Allow, "%s: missing fields are zero values", who)
	}
}
