package dbproxy_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

const dropletDelete = "DELETE /v2/droplets/1"

// requestEnv classifies dropletDelete as [write].
func requestEnv() *env {
	e := newEnv(rules)
	e.dialect.res[dropletDelete] = result(cWrite, nil, nil)
	return e
}

// request is an http request with fields and the text its approvers read.
func request(fields map[string]any, approval string) dbproxy.Op {
	return dbproxy.Op{Kind: "request", Text: dropletDelete, Fields: fields, Approval: approval}
}

// The fields of an op reach the policy, also when it is decided again with
// its approval; such a decision never comes from the cache and never enters it.
func TestGuardQueryFields(t *testing.T) {
	e := requestEnv()
	e.pdp.rule = func(r gateway.AccessRequest) gateway.Decision {
		if r.Query["verb"] == "delete" {
			return denyClasses("ask ops", "approval", "write")(r)
		}
		return gateway.Decision{Allow: true}
	}
	e.approve = approveWith(nil, 0)
	g := e.guard(t)
	asked := func(op dbproxy.Op) (dbproxy.Verdict, []gateway.AccessRequest) {
		n := len(e.pdp.decisions())
		return check(t, g, op), e.pdp.decisions()[n:]
	}

	get, del := map[string]any{"verb": "get"}, map[string]any{"verb": "delete"}
	v, rs := asked(request(get, ""))
	assert.True(t, v.Allow)
	require.Len(t, rs, 1)
	assert.Equal(t, get, rs[0].Query)
	assert.Equal(t, []string{"write"}, rs[0].Classes)

	v, rs = asked(request(del, ""))
	assert.Equal(t, []string{"approval"}, v.Obligations, "the same classes, other fields")
	require.Len(t, rs, 1)
	assert.Equal(t, del, rs[0].Query)

	v, err := g.Approve(t.Context(), request(del, ""), v, noNotice)
	require.NoError(t, err)
	assert.True(t, v.Allow)
	last := e.pdp.decisions()[len(e.pdp.decisions())-1]
	assert.True(t, last.ApprovalGranted)
	assert.Equal(t, del, last.Query, "decided again with the fields")

	v, rs = asked(request(nil, ""))
	assert.True(t, v.Allow)
	assert.Len(t, rs, 1, "a decision with fields never enters the cache")
	_, rs = asked(request(nil, ""))
	assert.Empty(t, rs, "an op without fields is cached")
	v, _ = asked(request(del, ""))
	assert.False(t, v.Allow, "an op with fields never reads the cache")
	_, rs = asked(request(map[string]any{}, ""))
	assert.Len(t, rs, 1, "nor does one whose fields are empty")
}

// The http fields of a site reach the policy as they are; the same request
// twice is decided twice.
func TestGuardSiteFields(t *testing.T) {
	e := requestEnv()
	g := e.guard(t)
	fields := map[string]any{"method": "DELETE", "host": "app.example.test", "path": "/v2/droplets/1", "raw_path": "/v2/droplets/1",
		"content_type": "", "grpc_method": "", "query_keys": []string{}, "content_length": int64(-1), "is_websocket": false}
	for range 2 {
		assert.True(t, check(t, g, request(fields, "")).Allow)
	}
	rs := e.pdp.decisions()
	require.Len(t, rs, 2)
	assert.Equal(t, fields, rs[0].Query)
	assert.Equal(t, fields, rs[1].Query)
	assert.EqualValues(t, 1, e.dialect.calls.Load(), "its classes stay cached")
}

// Approval is what the approvers read and what the approval covers; the
// policy and denials keep the operation text.
func TestApprovalOverride(t *testing.T) {
	const withBody = dropletDelete + "\nbody sha256: 00ff"
	assert.Equal(t, "-- database: \n"+dropletDelete, dbproxy.ApprovalText(request(nil, "")), "without it the text is built")
	for _, kind := range []string{"request", "query", "tool_call", "file"} {
		assert.Equal(t, withBody, dbproxy.ApprovalText(dbproxy.Op{Kind: kind, Text: "x", DB: "app", Params: []string{"1"}, Approval: withBody}), kind)
	}

	e := requestEnv()
	e.pdp.rule = denyClasses("ask ops", "approval", "write")
	e.approve = approveWith(nil, 0)
	approver := &fakeApprover{ticket: gateway.ApprovalTicket{ID: "a1", URL: "u", Status: "pending"}}
	e.approver = approver
	g := e.guard(t)
	op := request(nil, withBody)
	v, err := approve(t, g, op, noNotice)
	require.NoError(t, err)
	assert.True(t, v.Allow)
	require.Len(t, e.approved, 1)
	assert.Equal(t, withBody, e.approved[0].Command)
	assert.False(t, g.RetryApproval(t.Context(), op, check(t, g, op)).Allow)
	require.Len(t, approver.asked, 1)
	assert.Equal(t, withBody, approver.asked[0].Command)

	long := request(nil, strings.Repeat("x", 16385))
	v, err = approve(t, g, long, noNotice)
	require.NoError(t, err)
	assert.Equal(t, dbproxy.TooLongToApprove, v.Message, "the bound holds for it")
	assert.Len(t, e.approved, 1)

	e.pdp.set(denyClasses("frozen", "", "write"))
	assert.Equal(t, "frozen", check(t, g, op).Message)
	require.Len(t, e.denials, 1)
	assert.Equal(t, dropletDelete, e.denials[0].Command)
	for _, r := range e.pdp.decisions() {
		assert.Equal(t, dropletDelete, r.Command)
	}
}

// An approval of a statement covers its executes with the same Approval only.
func TestApprovalOverrideStatement(t *testing.T) {
	e, g := writeEnv(t)
	op := func(kind, approval string) dbproxy.Op {
		return dbproxy.Op{Kind: kind, Text: "update t set a = $1", Statement: "s1", DB: "app", Approval: approval}
	}
	for i, tc := range []struct{ kind, approval, other string }{
		{"parse", "first", "second"},
		{"execute", "second", "first"},
	} {
		v, err := approve(t, g, op(tc.kind, tc.approval), noNotice)
		require.NoError(t, err)
		require.True(t, v.Allow)
		assert.Equal(t, tc.approval, e.approved[i].Command)
		assert.True(t, check(t, g, op("execute", tc.approval)).Allow, "covered by the approved %s", tc.kind)
		for _, other := range []string{tc.other, ""} {
			assert.Equal(t, []string{"approval"}, check(t, g, op("execute", other)).Obligations, "%q asks again after the %s", other, tc.kind)
		}
	}
}

// Guards of one type with their own Cache never share classes, neither in
// Check nor in the querylog writer; without Cache a type shares its cache.
func TestGuardCacheSeparates(t *testing.T) {
	typ := newEnv(rules).typ
	// classes are those of dropletDelete on a new Guard whose dialect says c:
	// the checked ones and the logged ones.
	classes := func(cache string, c shellclass.Class) (checked, logged []string) {
		e := newEnv(rules)
		e.dialect.res[dropletDelete] = result([]shellclass.Class{c}, nil, nil)
		g := dbproxy.NewGuard(&gateway.Session{Recording: e.sink}, e.hooks(), dbproxy.GuardConfig{Type: typ, Cache: cache, Dialect: e.dialect})
		g.Log(dbproxy.Entry{Kind: "request", Text: dropletDelete})
		checked = check(t, g, request(nil, "")).Classes
		g.Close()
		require.Len(t, e.sink.entries, 1)
		return checked, e.sink.entries[0].Classes
	}
	for _, tc := range []struct {
		cache string
		says  shellclass.Class
		want  string
	}{
		{typ + ":a", shellclass.Destructive, "destructive"},
		{typ + ":b", shellclass.Read, "read"},
		{typ + ":a", shellclass.Read, "destructive"}, // the cache of a
		{"", shellclass.Write, "write"},
		{typ, shellclass.Read, "write"}, // "" is the cache of the type
	} {
		checked, logged := classes(tc.cache, tc.says)
		assert.Equal(t, []string{tc.want}, checked, "checked, cache %q", tc.cache)
		assert.Equal(t, []string{tc.want}, logged, "logged, cache %q", tc.cache)
	}
}

// Free tells a caller that no rule applies to the session now: it follows
// the snapshot, is false for an agent and does not allocate.
func TestGuardFree(t *testing.T) {
	assert.True(t, newGuard(&spySink{}, nil).Free(), "no PDP")

	e := newEnv(gateway.QueryProfile{})
	g := e.guard(t)
	assert.True(t, g.Free(), "a person without rules")
	assert.Zero(t, testing.AllocsPerRun(100, func() { g.Free() }))
	assert.Equal(t, 1, e.pdp.profiles, "the profile is read once per snapshot")
	e.pdp.profile = rules
	e.pdp.set(nil)
	assert.False(t, g.Free(), "a rule came")
	e.pdp.profile = gateway.QueryProfile{}
	e.pdp.set(nil)
	assert.True(t, g.Free(), "the rule is gone")

	agent := newEnv(gateway.QueryProfile{})
	agent.limits = &gateway.AgentLimits{MaxQueries: 1}
	assert.False(t, agent.guard(t).Free(), "an agent is always checked")
}
