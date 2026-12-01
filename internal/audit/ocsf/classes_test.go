package ocsf

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
)

var (
	testUser = uuid.MustParse("01900000-0000-7000-8000-000000000001")
	testRun  = uuid.MustParse("01900000-0000-7000-8000-0000000000cc")
	testSess = uuid.MustParse("01900000-0000-7000-8000-0000000000dd")
)

// auditNative is an audit event of a user on a resource.
func auditNative(action string) export.Native {
	return export.Native{
		ID: uuid.MustParse("01900000-0000-7000-8000-0000000000aa"), OrgID: uuid.MustParse("01900000-0000-7000-8000-0000000000bb"),
		Category: export.CategoryOf(export.StreamAudit, action), Action: action, Time: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		Actor:  export.NativeActor{Kind: "user", UserID: &testUser, Login: "alice", Email: "alice@example.com"},
		Target: export.NativeTarget{Type: "resource", ID: "01900000-0000-7000-8000-0000000000ee", Name: "db1", ResourceType: "postgres"},
		IP:     "10.0.0.1",
	}
}

// agentDeny is a session.deny of an agent run with classes.
func agentDeny(classes ...any) export.Native {
	n := auditNative("session.deny")
	n.Actor.Kind, n.Actor.AgentRunID, n.Actor.Agent = "gateway", &testRun, "claude"
	n.Data = map[string]any{"kind": "exec", "target": "cat /etc/shadow", "reason": "denied", "classes": classes, "agent_run_id": testRun.String()}
	return n
}

// sessionNative is a session event on a resource of type rt.
func sessionNative(action, rt, kind string) export.Native {
	n := auditNative(action)
	n.Target = export.NativeTarget{Type: "session", ID: testSess.String(), Name: "box", ResourceType: rt}
	n.SessionID, n.SessionKind = &testSess, kind
	return n
}

// queryNative is a query event of kind on a resource of type rt.
func queryNative(kind, rt, text string, classes ...string) export.Native {
	n := auditNative("query." + kind)
	n.Category = export.CategoryOf(export.StreamQueries, kind)
	n.Target.ResourceType, n.SessionID, n.SessionKind = rt, &testSess, "stream"
	n.Query = &export.NativeQuery{T: n.Time.Add(-time.Minute), Kind: kind, Text: text, Classes: classes, Decision: "allow", DBName: "app"}
	return n
}

// withTarget sets the target of n.
func withTarget(n export.Native, typ, id string) export.Native {
	n.Target = export.NativeTarget{Type: typ, ID: id}
	return n
}

type classCase struct {
	name          string
	n             export.Native
	uid, activity int
}

// classCases cover every row of the class table.
func classCases() []classCase {
	user := func(a string) export.Native { return withTarget(auditNative(a), "user", testUser.String()) }
	return []classCase{
		{"auth.login", user("auth.login"), 3002, 1}, {"cli.login", user("cli.login"), 3002, 1},
		{"auth.mfa.fail", user("auth.mfa.fail"), 3002, 1}, {"auth.logout", user("auth.logout"), 3002, 2},
		{"cli.logout", user("cli.logout"), 3002, 2}, {"cli_session.revoke", withTarget(auditNative("cli_session.revoke"), "cli_session", "c1"), 3002, 2},
		{"mfa.challenge.confirm", user("mfa.challenge.confirm"), 3002, 99},
		{"session.deny-agent-secrets", agentDeny("read", "secrets"), 2004, 1}, {"session.deny-agent-egress", agentDeny("egress"), 2004, 1},
		{"agent.run.pause", withTarget(auditNative("agent.run.pause"), "agent_run", testRun.String()), 2004, 1},
		{"access.break_glass", auditNative("access.break_glass"), 2004, 1}, {"export.gap", withTarget(auditNative("export.gap"), "audit_sink", "s1"), 2004, 1},
		{"session.deny", auditNative("session.deny"), 3003, 1}, {"session.deny-agent-write", agentDeny("write"), 3003, 1},
		{"access.grant.create", auditNative("access.grant.create"), 3003, 1}, {"access.request.approve", auditNative("access.request.approve"), 3003, 1},
		{"access.break_glass.review", auditNative("access.break_glass.review"), 3003, 1},
		{"access.grant.revoke", auditNative("access.grant.revoke"), 3003, 99}, {"access.request.create", auditNative("access.request.create"), 3003, 99},
		{"access.request.deny", auditNative("access.request.deny"), 3003, 99}, {"approval.decide", auditNative("approval.decide"), 3003, 99},
		{"auth.setup", user("auth.setup"), 3007, 1}, {"member.accept", user("member.accept"), 3007, 1},
		{"member.remove", withTarget(auditNative("member.remove"), "member", testUser.String()), 3007, 3}, {"profile.delete", user("profile.delete"), 3007, 3},
		{"member.role_update", user("member.role_update"), 3007, 16}, {"auth.password_reset", user("auth.password_reset"), 3007, 9},
		{"profile.password_change", user("profile.password_change"), 3007, 8}, {"mfa.factor.add", user("mfa.factor.add"), 3007, 12},
		{"mfa.factor.delete", user("mfa.factor.delete"), 3007, 13}, {"ssh_key.add", withTarget(auditNative("ssh_key.add"), "ssh_key", "k1"), 3007, 18},
		{"ssh_key.delete", auditNative("ssh_key.delete"), 3007, 19}, {"member.invite", withTarget(auditNative("member.invite"), "", ""), 3007, 99},
		{"profile.update", user("profile.update"), 3007, 2}, {"ssh_key.update", auditNative("ssh_key.update"), 3007, 2},
		{"team.create", withTarget(auditNative("team.create"), "team", "t1"), 3006, 6}, {"team.delete", auditNative("team.delete"), 3006, 5},
		{"team.rename", auditNative("team.rename"), 3006, 9}, {"team.member_add", auditNative("team.member_add"), 3006, 3},
		{"team.member_remove", auditNative("team.member_remove"), 3006, 4},
		{"access.binding.create", withTarget(auditNative("access.binding.create"), "binding", "b1"), 3008, 6},
		{"access.binding.delete", withTarget(auditNative("access.binding.delete"), "", ""), 3008, 7},
		{"session.start-ssh", sessionNative("session.start", "ssh", "terminal"), 4007, 1}, {"session.end-ssh", sessionNative("session.end", "ssh", "exec"), 4007, 2},
		{"session.terminate-ssh", sessionNative("session.terminate", "ssh", "terminal"), 4007, 3},
		{"session.start-tunnel", sessionNative("session.start", "ssh", "stream"), 4014, 1}, {"session.end-tunnel", sessionNative("session.end", "ssh", "stream"), 4014, 2},
		{"session.terminate-tunnel", sessionNative("session.terminate", "ssh", "stream"), 4014, 99},
		{"session.start-tcp", sessionNative("session.start", "tcp", "stream"), 4001, 1}, {"session.end-udp", sessionNative("session.end", "udp", "datagram"), 4001, 2},
		{"session.terminate-telnet", sessionNative("session.terminate", "telnet", "terminal"), 4001, 3},
		{"session.start-other", sessionNative("session.start", "", "terminal"), 4001, 1},
		{"session.start-postgres", sessionNative("session.start", "postgres", "stream"), 6005, 3}, {"session.end-mysql", sessionNative("session.end", "mysql", "stream"), 6005, 99},
		{"session.terminate-redis", sessionNative("session.terminate", "redis", "stream"), 6005, 99},
		{"session.start-mongodb", sessionNative("session.start", "mongodb", "stream"), 6005, 3}, {"session.start-elasticsearch", sessionNative("session.start", "elasticsearch", "stream"), 6005, 3},
		{"session.start-mcp", sessionNative("session.start", "mcp", "stream"), 6003, 99},
		{"query.query", queryNative("query", "postgres", "SELECT 1", "read"), 6005, 4}, {"query.command", queryNative("command", "redis", "GET k"), 6005, 4},
		{"query.file-upload", queryNative("file", "ssh", "open /srv/a", "write"), 6006, 1}, {"query.file-download", queryNative("file", "ssh", "open /srv/a", "read"), 6006, 2},
		{"query.file-open", queryNative("file", "ssh", "open /srv/a"), 6006, 99}, {"query.file-setstat", queryNative("file", "ssh", "setstat /srv/a"), 6006, 3},
		{"query.file-mkdir", queryNative("file", "ssh", "mkdir /srv/d"), 6006, 3}, {"query.file-remove", queryNative("file", "ssh", "remove /srv/a"), 6006, 4},
		{"query.file-rmdir", queryNative("file", "ssh", "rmdir /srv/d"), 6006, 4}, {"query.file-rename", queryNative("file", "ssh", "rename /a -> /b"), 6006, 5},
		{"query.file-posix-rename", queryNative("file", "ssh", "posix-rename@openssh.com /a -> /b"), 6006, 5}, {"query.file-stat", queryNative("file", "ssh", "stat /a"), 6006, 99},
		{"query.tool_call-read", queryNative("tool_call", "mcp", "search", "read"), 6003, 2}, {"query.tool_call-write", queryNative("tool_call", "mcp", "put", "read", "write"), 6003, 3},
		{"query.tool_call-destructive", queryNative("tool_call", "mcp", "drop", "write", "destructive"), 6003, 4},
		{"query.tool_call-other", queryNative("tool_call", "mcp", "ping"), 6003, 99}, {"query.query-mcp", queryNative("query", "mcp", "x", "read"), 6003, 2},
		{"resource.create", auditNative("resource.create"), 3004, 1}, {"policy.rule.add", auditNative("policy.rule.add"), 3004, 1},
		{"host.enroll", withTarget(auditNative("host.enroll"), "host", "h1"), 3004, 6}, {"resource.update", auditNative("resource.update"), 3004, 3},
		{"policy.rules.set", auditNative("policy.rules.set"), 3004, 3}, {"pool.rename", auditNative("pool.rename"), 3004, 3},
		{"audit_sink.reset", auditNative("audit_sink.reset"), 3004, 3}, {"ca.renew", auditNative("ca.renew"), 3004, 3},
		{"ca.rotation.start", auditNative("ca.rotation.start"), 3004, 3}, {"resource.host_key.pin", auditNative("resource.host_key.pin"), 3004, 3},
		{"agent.run.start", auditNative("agent.run.start"), 3004, 10}, {"agent.run.end", auditNative("agent.run.end"), 3004, 11},
		{"agent.run.resume", auditNative("agent.run.resume"), 3004, 13}, {"resource.delete", auditNative("resource.delete"), 3004, 4},
		{"agent.profile.revoke", auditNative("agent.profile.revoke"), 3004, 4}, {"lock.remove", withTarget(auditNative("lock.remove"), "", ""), 3004, 4},
		{"audit_sink.disabled", withTarget(auditNative("audit_sink.disabled"), "audit_sink", "s1"), 3004, 9},
		{"session.observe", sessionNative("session.observe", "ssh", "terminal"), 6003, 99}, {"recording.finish", auditNative("recording.finish"), 6003, 99},
		{"secret.fetch", auditNative("secret.fetch"), 6003, 99}, {"audit.test", withTarget(auditNative("audit.test"), "", ""), 6003, 99},
	}
}

// eventOf is the export event carrying n.
func eventOf(t testing.TB, n export.Native) export.Event {
	t.Helper()
	raw, err := json.Marshal(n)
	require.NoError(t, err)
	return export.Event{ID: n.ID, OrgID: n.OrgID, Category: n.Category, Action: n.Action, Time: n.Time, Raw: raw}
}

// mapped is Map of n without a chain, decoded.
func mapped(t *testing.T, n export.Native) (export.Record, map[string]any) {
	t.Helper()
	r, err := Map(eventOf(t, n), nil, "1.0.0")
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(r.Body, &m))
	return r, m
}

func TestOCSFClassTable(t *testing.T) {
	for _, c := range classCases() {
		r, m := mapped(t, c.n)
		assert.EqualValues(t, c.uid, m["class_uid"], c.name)
		assert.EqualValues(t, c.activity, m["activity_id"], c.name)
		assert.EqualValues(t, c.uid*100+c.activity, m["type_uid"], c.name)
		assert.NotEmpty(t, r.Name, c.name)
	}
	_, m := mapped(t, queryNative("file", "ssh", `rename "/a -> b" -> /c/d`))
	assert.Equal(t, map[string]any{"name": "a -> b", "path": "/a -> b", "type_id": 0.0}, m["file"])
	assert.Equal(t, map[string]any{"new_path": "/c/d"}, m["unmapped"].(map[string]any)["werbot"].(map[string]any)["data"])
	_, m = mapped(t, queryNative("file", "ssh", "open /srv/a [= /data/a]", "write"))
	assert.Equal(t, "/srv/a", m["file"].(map[string]any)["path"])
	_, m = mapped(t, queryNative("file", "ssh", `remove "a [= b"`))
	assert.Equal(t, "a [= b", m["file"].(map[string]any)["path"], "the gateway quotes a path holding \" [= \"")
}

// TestOCSFQueryNamesMatchExport: native and CEF name a query event by the
// class Map gives it (Ruling T5-b).
func TestOCSFQueryNamesMatchExport(t *testing.T) {
	for _, c := range classCases() {
		if c.n.Query == nil {
			continue
		}
		e := eventOf(t, c.n)
		want, err := Map(e, nil, "")
		require.NoError(t, err)
		got, err := export.FormatNative(e, nil)
		require.NoError(t, err)
		assert.Equal(t, want.Name, got.Name, c.name)
		assert.False(t, strings.HasPrefix(got.Name, "query."), c.name)
	}
}
