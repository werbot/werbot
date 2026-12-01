package export

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testEvent is the Event Read would return for n.
func testEvent(t testing.TB, n Native) Event {
	t.Helper()
	e, err := eventOf(n)
	require.NoError(t, err)
	return e
}

func testNative(action string) Native {
	user := uuid.MustParse("01900000-0000-7000-8000-000000000001")
	return Native{
		ID: uuid.MustParse("01900000-0000-7000-8000-0000000000aa"), OrgID: uuid.MustParse("01900000-0000-7000-8000-0000000000bb"),
		Category: CategoryOf(StreamAudit, action), Action: action, Time: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		Actor:  NativeActor{Kind: "user", UserID: &user, Login: "alice", Email: "alice@example.com"},
		Target: NativeTarget{Type: "resource", ID: "db1"},
		IP:     "10.0.0.1",
	}
}

func TestFormatNative(t *testing.T) {
	n := testNative("session.deny")
	n.Data = map[string]any{"reason": "denied"}
	e := testEvent(t, n)
	r, err := FormatNative(e, &Chain{UID: "sink"})
	require.NoError(t, err)
	assert.Equal(t, []byte(e.Raw), r.Body)
	assert.Equal(t, "session.deny", r.Name)
	assert.Equal(t, SeverityOf(n), r.Severity)
	assert.Equal(t, 3, r.Severity)
	assert.Equal(t, e.ID, r.ID)
	assert.Equal(t, e.Time, r.Time)

	long := testNative(strings.Repeat("é", 40))
	r, err = FormatNative(testEvent(t, long), nil)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("é", 16), r.Name, "cut to 32 bytes on a rune boundary")
}

// TestFormatQueryNames: a query event is named by its OCSF class, not by its
// "query.<kind>" action (Ruling T5-b).
func TestFormatQueryNames(t *testing.T) {
	for _, c := range []struct{ kind, resourceType, want string }{
		{"query", "postgres", "datastore_activity"},
		{"command", "redis", "datastore_activity"},
		{"file", "ssh", "file_hosting"},
		{"tool_call", "mcp", "api_activity"},
		{"query", "mcp", "api_activity"},
	} {
		n := testNative("query." + c.kind)
		n.Target.ResourceType = c.resourceType
		n.Query = &NativeQuery{Kind: c.kind, Text: "x"}
		e := testEvent(t, n)
		r, err := FormatNative(e, nil)
		require.NoError(t, err)
		assert.Equal(t, c.want, r.Name, c.kind)
		r, err = FormatCEF("1.0.0")(e, nil)
		require.NoError(t, err)
		assert.Equal(t, c.want, r.Name, c.kind)
		assert.True(t, strings.HasPrefix(string(r.Body), "CEF:0|Werbot|Werbot|1.0.0|"+c.want+"|"+c.want+"|"), string(r.Body))
	}
}

func TestSeverityOf(t *testing.T) {
	run := uuid.New()
	for _, c := range []struct {
		name string
		n    Native
		want int
	}{
		{"login", Native{Action: "auth.login"}, 1},
		{"deny", Native{Action: "session.deny"}, 3},
		{"mfa fail", Native{Action: "auth.mfa.fail"}, 3},
		{"request deny", Native{Action: "access.request.deny"}, 3},
		{"query deny", Native{Action: "query.query", Query: &NativeQuery{Kind: "query", Decision: "deny"}}, 3},
		{"query allow", Native{Action: "query.query", Query: &NativeQuery{Kind: "query", Decision: "allow"}}, 1},
		{"agent deny secrets", Native{Action: "session.deny", Actor: NativeActor{AgentRunID: &run},
			Data: map[string]any{"classes": []any{"read", "secrets"}}}, 4},
		{"agent deny egress", Native{Action: "session.deny", Actor: NativeActor{AgentRunID: &run},
			Data: map[string]any{"classes": []any{"egress"}}}, 4},
		{"agent deny other", Native{Action: "session.deny", Actor: NativeActor{AgentRunID: &run},
			Data: map[string]any{"classes": []any{"write"}}}, 3},
		{"user deny secrets", Native{Action: "session.deny", Data: map[string]any{"classes": []any{"secrets"}}}, 3},
		{"pause", Native{Action: "agent.run.pause"}, 4},
		{"break glass", Native{Action: "access.break_glass"}, 4},
		{"break glass review", Native{Action: "access.break_glass.review"}, 1},
		{"gap", Native{Action: "export.gap"}, 4},
	} {
		assert.Equal(t, c.want, SeverityOf(c.n), c.name)
	}
}

// TestDecisionOf: refused sessions and commands (session.command_denied is
// written by session.writeDenial) are "deny"; a query event has its own.
func TestDecisionOf(t *testing.T) {
	for _, c := range []struct {
		n    Native
		want string
	}{
		{Native{Action: "session.deny"}, "deny"},
		{Native{Action: "session.command_denied"}, "deny"},
		{Native{Action: "session.start"}, ""},
		{Native{Action: "query.query", Query: &NativeQuery{Decision: "approval"}}, "approval"},
		{Native{Action: "query.query", Query: &NativeQuery{}}, ""},
	} {
		assert.Equal(t, c.want, DecisionOf(c.n), c.n.Action)
	}
	assert.Equal(t, 3, SeverityOf(Native{Action: "session.command_denied"}))
}

func TestFormatCEF(t *testing.T) {
	cef := FormatCEF("1.0.0")
	n := testNative("session.deny")
	run := uuid.MustParse("01900000-0000-7000-8000-0000000000cc")
	n.Actor.AgentRunID, n.Actor.Agent = &run, "claude"
	n.Data = map[string]any{"reason": "a=b\nc"}
	r, err := cef(testEvent(t, n), nil)
	require.NoError(t, err)
	s := string(r.Body)
	assert.True(t, strings.HasPrefix(s, "CEF:0|Werbot|Werbot|1.0.0|session.deny|session.deny|7|"), s)
	for _, part := range []string{
		"rt=1796119200000", "externalId=" + n.ID.String(), "cat=sessions", "cs1Label=org cs1=" + n.OrgID.String(),
		"suser=alice", "suid=" + n.Actor.UserID.String(), "src=10.0.0.1", "cs2Label=target cs2=resource:db1",
		"cs3Label=agent cs3=claude", "act=deny", `msg={"reason":"a\=b\\nc"}`,
	} {
		assert.Contains(t, s, part)
	}
	assert.Equal(t, "session.deny", r.Name)
	assert.Equal(t, 3, r.Severity)

	n = testNative("x|y\\z")
	n.Actor = NativeActor{Kind: "system"}
	n.Target, n.IP = NativeTarget{}, ""
	n.Data = nil
	r, err = cef(testEvent(t, n), nil)
	require.NoError(t, err)
	s = string(r.Body)
	assert.True(t, strings.HasPrefix(s, `CEF:0|Werbot|Werbot|1.0.0|x\|y\\z|x\|y\\z|3|rt=`), s)
	for _, absent := range []string{"suser=", "suid=", "src=", "cs2", "cs3", "act=", "msg="} {
		assert.NotContains(t, s, absent, "empty keys are not written")
	}

	n = testNative("query.query")
	n.Query = &NativeQuery{Kind: "query", Text: "SELECT 1\r\nWHERE a=b \\ " + strings.Repeat("я", 1100), Decision: "allow"}
	r, err = cef(testEvent(t, n), nil)
	require.NoError(t, err)
	s = string(r.Body)
	assert.NotContains(t, s, "\n")
	assert.NotContains(t, s, "\r")
	_, msg, ok := strings.Cut(s, " msg=")
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(msg, `SELECT 1\r\nWHERE a\=b \\ я`), msg)
	assert.Equal(t, 1023, len([]rune(unescapeCEF(msg))), "msg is cut to 1023 characters")
	assert.Equal(t, 9, cefSeverity(4))
}

// unescapeCEF reverses the header and extension escaping.
func unescapeCEF(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\|`, `|`, `\=`, `=`, `\r`, "\r", `\n`, "\n").Replace(s)
}

func TestFormatCEFMsgIsData(t *testing.T) {
	n := testNative("member.invite")
	n.Data = map[string]any{"email": "bob@example.com", "n": json.Number("12345678901234567890")}
	r, err := FormatCEF("dev")(testEvent(t, n), nil)
	require.NoError(t, err)
	_, msg, _ := strings.Cut(string(r.Body), " msg=")
	assert.JSONEq(t, `{"email":"bob@example.com","n":12345678901234567890}`, unescapeCEF(msg))
}
