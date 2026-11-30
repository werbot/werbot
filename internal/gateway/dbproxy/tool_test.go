package dbproxy_test

import (
	"strings"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// toolGuard is a Guard of e for tool calls: action mcp.call, no dialect.
func toolGuard(t *testing.T, e *env) *dbproxy.Guard {
	t.Helper()
	g := dbproxy.NewGuard(&gateway.Session{Recording: e.sink}, e.hooks(),
		dbproxy.GuardConfig{Type: e.typ, Action: "mcp.call", Metrics: e.reg})
	t.Cleanup(g.Close)
	return g
}

// toolCall is a call of tool with one argument id, classified as classes.
func toolCall(tool string, id int64, classes ...string) dbproxy.Op {
	return dbproxy.Op{Kind: "tool_call", Text: tool, Classes: classes,
		Args: cedar.NewRecord(cedar.RecordMap{"id": cedar.Long(id)}), Params: []string{`{"id":` + cedar.Long(id).String() + `}`}}
}

// Ruling C6: without custom Cedar the decision depends only on the classes,
// so other arguments reuse the cached decision; with custom Cedar
// (TextDependent) every call is evaluated with its tool and arguments.
func TestGuardMCPAction(t *testing.T) {
	e := newEnv(rules)
	g := toolGuard(t, e)
	require.True(t, check(t, g, toolCall("get_issue", 1, "read")).Allow)
	ds := e.pdp.decisions()
	require.Len(t, ds, 1)
	assert.Equal(t, "mcp.call", ds[0].Action)
	assert.Equal(t, "get_issue", ds[0].Tool)
	assert.True(t, cedar.NewRecord(cedar.RecordMap{"id": cedar.Long(1)}).Equal(ds[0].Args), "args %s", ds[0].Args)
	assert.Equal(t, []string{"read"}, ds[0].Classes)

	check(t, g, toolCall("get_issue", 1, "read"))
	check(t, g, toolCall("get_issue", 2, "read"))
	assert.Len(t, e.pdp.decisions(), 1, "no custom Cedar: the decision cache serves other arguments")

	e = newEnv(gateway.QueryProfile{Rules: true, TextDependent: true})
	g = toolGuard(t, e)
	check(t, g, toolCall("get_issue", 1, "read"))
	check(t, g, toolCall("get_issue", 1, "read"))
	check(t, g, toolCall("get_issue", 2, "read"))
	ds = e.pdp.decisions()
	require.Len(t, ds, 3, "custom Cedar: every call is evaluated")
	assert.True(t, cedar.NewRecord(cedar.RecordMap{"id": cedar.Long(2)}).Equal(ds[2].Args))
}

// Ruling C5: two resources of one type classify one tool name differently;
// each Guard keeps the classes of its own call, never a shared cache's.
func TestToolClassesNotShared(t *testing.T) {
	e1, e2 := newEnv(rules), newEnv(rules)
	e2.typ = e1.typ
	e1.pdp.rule, e2.pdp.rule = denyClasses("", "", "destructive"), denyClasses("", "", "destructive")
	g1, g2 := toolGuard(t, e1), toolGuard(t, e2)

	v1 := check(t, g1, toolCall("delete_issue", 1, "read"))
	v2 := check(t, g2, toolCall("delete_issue", 1, "destructive"))
	assert.True(t, v1.Allow)
	assert.Equal(t, []string{"read"}, v1.Classes)
	assert.False(t, v2.Allow, "the second resource's classes decide its call")
	assert.Equal(t, []string{"destructive"}, v2.Classes)

	v := check(t, g1, dbproxy.Op{Kind: "tool_call", Text: "unknown"})
	assert.Equal(t, []string{"opaque"}, v.Classes, "a call without classes is opaque")
	v = check(t, g1, dbproxy.Op{Kind: "tool_call", Text: "unknown", Classes: []string{}})
	assert.Equal(t, []string{"opaque"}, v.Classes, "empty classes are opaque")
}

// argsRule asks for an approval of every call and, once granted, denies one
// whose argument id exceeds 100: a custom forbid on the arguments.
func argsRule(r gateway.AccessRequest) gateway.Decision {
	if !r.ApprovalGranted {
		return gateway.Decision{Reasons: []string{"command:r1"}, Obligations: []string{"approval"}}
	}
	if v, ok := r.Args.Get("id"); ok && v.(cedar.Long) > 100 {
		return gateway.Decision{Reasons: []string{"custom:c1:0"}, Message: "id too large"}
	}
	return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
}

// Ruling G2: the decision after an approval keeps the tool and arguments.
func TestApprovedKeepsArgs(t *testing.T) {
	e := newEnv(rules)
	e.pdp.rule = argsRule
	e.approve = approveWith(nil, time.Minute)
	g := toolGuard(t, e)
	notify := func(string, string, time.Duration) error { return nil }

	v, err := approve(t, g, toolCall("pay", 101, "write"), notify)
	require.NoError(t, err)
	assert.False(t, v.Allow, "an argument rule denies after the approval")
	assert.Equal(t, "id too large", v.Message)
	ds := e.pdp.decisions()
	assert.Equal(t, "pay", ds[len(ds)-1].Tool)
	assert.True(t, ds[len(ds)-1].ApprovalGranted)

	v, err = approve(t, g, toolCall("pay", 5, "write"), notify)
	require.NoError(t, err)
	assert.True(t, v.Allow)

	a := &fakeApprover{ticket: gateway.ApprovalTicket{ID: "a1", URL: retryURL, Status: "approved"}}
	e.approver = a
	g = toolGuard(t, e)
	v = retry(t, g, toolCall("pay", 101, "write"))
	assert.False(t, v.Allow, "retry mode decides again with the arguments too")
	assert.Equal(t, "id too large", v.Message)
}

// Ruling C7: a tool call's approval text is the tool and its canonical
// arguments, without a database line, under the approval text limit.
func TestApprovalTextToolCall(t *testing.T) {
	op := toolCall("get_issue", 7, "write")
	op.DB = "ignored"
	assert.Equal(t, `get_issue {"id":7}`, dbproxy.ApprovalText(op))
	assert.Equal(t, "get_issue", dbproxy.ApprovalText(dbproxy.Op{Kind: "tool_call", Text: "get_issue"}))

	e := newEnv(rules)
	e.pdp.rule = argsRule
	e.approve = approveWith(nil, time.Minute)
	g := toolGuard(t, e)
	_, err := approve(t, g, op, func(string, string, time.Duration) error { return nil })
	require.NoError(t, err)
	require.Len(t, e.approved, 1)
	assert.Equal(t, `get_issue {"id":7}`, e.approved[0].Command)

	long := toolCall("get_issue", 7, "write")
	long.Params = []string{`{"s":"` + strings.Repeat("x", 16384) + `"}`}
	v, err := approve(t, g, long, func(string, string, time.Duration) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, dbproxy.TooLongToApprove, v.Message)
	assert.Len(t, e.approved, 1, "no approval is asked for a text the approvers cannot see whole")
}

// Ruling O3: tool calls of an agent do not count toward MaxQueries.
func TestToolCallsNotCounted(t *testing.T) {
	e := newEnv(rules)
	e.limits = &gateway.AgentLimits{MaxQueries: 1}
	g := toolGuard(t, e)
	for range 3 {
		assert.True(t, check(t, g, toolCall("get_issue", 1, "read")).Allow)
	}
}

// A Guard without a dialect (tool calls) judges any text it is asked to
// classify as opaque instead of panicking.
func TestNilDialectOpaque(t *testing.T) {
	e := newEnv(rules)
	g := toolGuard(t, e)
	assert.Equal(t, []string{"opaque"}, check(t, g, query("select 1")).Classes)
	assert.NotPanics(t, func() { g.Classify("select 1") })
	assert.Equal(t, sqlclass.Opaque(), g.Classify("select 1"))
}
