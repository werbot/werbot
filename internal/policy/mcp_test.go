package policy

import (
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/werbot/werbot/internal/connector/mcp" // a type with a call action
)

var mcpResID = uuid.MustParse("019a0000-0000-7000-8000-000000000201")

// mcpSnap is agentSnap(rules...) with the mcp resource "gh" bound to alice
// too and the given custom Cedar texts.
func mcpSnap(custom []string, rules ...SnapshotCommandRule) Snapshot {
	s := agentSnap(rules...)
	s.Resources = append(s.Resources, SnapshotResource{ID: mcpResID, Name: "gh", Type: "mcp"})
	s.Bindings[0].ResourceIDs = []uuid.UUID{resID, mcpResID}
	for i, text := range custom {
		s.CustomPolicies = append(s.CustomPolicies, SnapshotCustomPolicy{ID: uuid.NewSHA1(customID, []byte{byte(i)}), Cedar: text})
	}
	return s
}

// mcpRule is a command rule of alice on gh.
func mcpRule(id uuid.UUID, effect string, classes ...string) SnapshotCommandRule {
	r := userRule(id, effect, "", classes...)
	r.ResourceIDs = []uuid.UUID{mcpResID}
	return r
}

// mcpAgentRule is a command rule of every agent on gh.
func mcpAgentRule(id uuid.UUID, effect string, classes ...string) SnapshotCommandRule {
	r := agentRule(id, effect, classes...)
	r.ResourceIDs = []uuid.UUID{mcpResID}
	return r
}

// callReq is alice's mcp.call of tool on gh with args and classes.
func callReq(tool string, args cedar.RecordMap, classes ...string) Request {
	r := req("10.1.2.3", "DE", "")
	r.ResourceID, r.Action, r.Kind, r.Command, r.Classes = mcpResID, "mcp.call", "stream", tool, classes
	r.Tool, r.Args = tool, cedar.NewRecord(args)
	return r
}

// custom0 is the reason of the first policy of the first custom text of mcpSnap.
var custom0 = "custom:" + uuid.NewSHA1(customID, []byte{0}).String() + ":0"

func TestSchemaMCPCall(t *testing.T) {
	var s schema.Schema
	require.NoError(t, s.UnmarshalCedar([]byte(Schema())))
	res, err := s.Resolve()
	require.NoError(t, err)
	for _, action := range []string{"mcp.call", "ssh.exec"} {
		a, ok := res.Actions[cedar.NewEntityUID("Werbot::Action", cedar.String(action))]
		require.True(t, ok, action)
		assert.Equal(t, resolved.StringType{}, a.AppliesTo.Context["tool"].Type, action)
		assert.Equal(t, resolved.RecordType{}, a.AppliesTo.Context["args"].Type, "%s: args is a closed empty record", action)
	}
}

func TestCompileMCP(t *testing.T) {
	_, text, err := Compile(mcpSnap(nil, mcpRule(denyID, "deny", "destructive"), mcpAgentRule(allowID, "allow", "write")))
	require.NoError(t, err)
	assert.Contains(t, policyOf(t, text, "command:"+denyID.String()), `Werbot::Action::"mcp.call"`, "command rules cover the call action")
	assert.Contains(t, policyOf(t, text, "command:"+allowID.String()), `Werbot::Action::"mcp.call"`, "agent permits cover it too")
	assert.Contains(t, text, `@id("agent:baseline:mcp_connect")`)
	assert.Contains(t, text, `@id("agent:baseline:mcp_read")`)
}

// policyOf is the policy of the compiled text with @id id, up to its ';'.
func policyOf(t *testing.T, text, id string) string {
	t.Helper()
	_, after, ok := strings.Cut(text, `@id("`+id+`")`)
	require.True(t, ok, id)
	p, _, _ := strings.Cut(after, ";")
	return p
}

func TestMCPCallDecisions(t *testing.T) {
	d := authorize(t, mcpSnap(nil), callReq("anything", nil, "opaque"))
	assert.True(t, d.Allow, "a binding permits any tool: %v", d.Reasons)

	s := mcpSnap(nil, mcpRule(denyID, "deny", "destructive"))
	d = authorize(t, s, callReq("drop", nil, "destructive"))
	assert.False(t, d.Allow)
	assert.Equal(t, []string{"command:" + denyID.String()}, d.Reasons)

	d = authorize(t, mcpSnap(nil, mcpRule(apprID, "approval", "write")), callReq("edit", nil, "write"))
	assert.False(t, d.Allow)
	assert.Equal(t, []string{ObligationApproval}, d.Obligations)

	agent := func(classes ...string) Request { return asAgent(callReq("t", nil, classes...), agent1ID, userID) }
	d = authorize(t, mcpSnap(nil), agent("read"))
	assert.True(t, d.Allow, "%v", d.Reasons)
	assert.Contains(t, d.Reasons, "agent:baseline:mcp_read")
	assert.False(t, authorize(t, mcpSnap(nil), agent("opaque")).Allow)
	assert.False(t, authorize(t, mcpSnap(nil), agent("write")).Allow)
	assert.True(t, authorize(t, mcpSnap(nil, mcpAgentRule(allowID, "allow", "write")), agent("write")).Allow, "an allow rule for agents opens write")
	d = authorize(t, mcpSnap(nil), agent("destructive"))
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reasons, "agent:baseline:dangerous")
}

// Ruling C10: an agent's mcp.connect is no database connect: it needs no
// agent_readonly credential.
func TestAgentConnectMCPNotDatabase(t *testing.T) {
	connect := asAgent(callReq("", nil), agent1ID, userID)
	connect.Action, connect.Kind, connect.Port = "mcp.connect", "stream", 443
	d := authorize(t, mcpSnap(nil), connect)
	assert.True(t, d.Allow, "%v", d.Reasons)
	assert.Contains(t, d.Reasons, "agent:baseline:mcp_connect")
	assert.NotContains(t, d.Reasons, "agent:baseline:db_readonly")
	connect.Kind = ""
	assert.True(t, authorize(t, mcpSnap(nil), connect).Allow, "the resource info check of the proxy tools")
	connect.Kind = "terminal"
	assert.False(t, authorize(t, mcpSnap(nil), connect).Allow, "only a stream or the resource info check")
	for _, line := range strings.Split(baselineText(), "\n") {
		if strings.Contains(line, "Werbot::Agent, action in [") && strings.Contains(line, `"postgres.connect"`) {
			assert.NotContains(t, line, `"mcp.connect"`, "db_connect and db_readonly leave mcp out")
		}
	}
}

// Ruling G22: deny, approval and agent allow rules reach mcp.call.
func TestCommandRuleCoversCall(t *testing.T) {
	agent := asAgent(callReq("t", nil, "write"), agent1ID, userID)
	d := authorize(t, mcpSnap(nil, mcpAgentRule(apprID, "approval", "write")), agent)
	assert.Equal(t, []string{ObligationApproval}, d.Obligations, "%v", d.Reasons)
	agent.ApprovalGranted = true
	assert.True(t, authorize(t, mcpSnap(nil, mcpAgentRule(apprID, "approval", "write")), agent).Allow)
	d = authorize(t, mcpSnap(nil, mcpRule(denyID, "deny", "write")), callReq("t", nil, "write"))
	assert.Contains(t, d.Reasons, "command:"+denyID.String())
}

const argsForbid = `forbid (principal, action == Werbot::Action::"mcp.call", resource) when { context.args has amount && context.args.amount > 100 };`

func TestCustomArgsPolicy(t *testing.T) {
	require.NoError(t, ValidateCustom(argsForbid))
	assert.Error(t, ValidateCustom(`forbid (principal, action == Werbot::Action::"mcp.call", resource) when { context.args.amount > 100 };`),
		"an argument is read only under has")

	s := mcpSnap([]string{argsForbid})
	d := authorize(t, s, callReq("pay", cedar.RecordMap{"amount": cedar.Long(101)}, "write"))
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reasons, custom0)
	assert.True(t, authorize(t, s, callReq("pay", cedar.RecordMap{"amount": cedar.Long(5)}, "write")).Allow)
	assert.True(t, authorize(t, s, callReq("pay", nil, "write")).Allow)
}

// An argument of another type than the policy expects fails to evaluate: deny.
func TestArgsTypeErrorDenies(t *testing.T) {
	d := authorize(t, mcpSnap([]string{argsForbid}), callReq("pay", cedar.RecordMap{"amount": cedar.String("1000")}, "write"))
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reasons, "error:"+custom0)
}

func TestToolGlobPolicy(t *testing.T) {
	const glob = `forbid (principal, action == Werbot::Action::"mcp.call", resource) when { context.tool like "delete_*" };`
	require.NoError(t, ValidateCustom(glob))
	s := mcpSnap([]string{glob})
	d := authorize(t, s, callReq("delete_issue", nil, "write"))
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reasons, custom0)
	assert.True(t, authorize(t, s, callReq("get_issue", nil, "write")).Allow)
}

// Ruling T2-a: a boolean argument is a Cedar Bool, so a forbid comparing it
// with true applies (ArgsToCedar maps JSON true to Bool true).
func TestArgsBoolPolicy(t *testing.T) {
	const force = `forbid (principal, action == Werbot::Action::"mcp.call", resource) when { context.args has force && context.args.force == true };`
	require.NoError(t, ValidateCustom(force))
	s := mcpSnap([]string{force})
	d := authorize(t, s, callReq("push", cedar.RecordMap{"force": cedar.Boolean(true)}, "write"))
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reasons, custom0)
	assert.True(t, authorize(t, s, callReq("push", cedar.RecordMap{"force": cedar.Boolean(false)}, "write")).Allow)
}
