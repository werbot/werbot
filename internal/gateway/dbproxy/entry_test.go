package dbproxy_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

func marshal(t *testing.T, e dbproxy.Entry) string {
	t.Helper()
	b, err := json.Marshal(e)
	require.NoError(t, err)
	return string(b)
}

func TestEntryJSON(t *testing.T) {
	e := dbproxy.Entry{
		T: 1500*time.Millisecond + 400*time.Nanosecond, Kind: "execute", Text: "select $1", DB: "app",
		Params: []string{"42"}, Statement: "s1", Decision: "allow", Rows: 1, Bytes: 12, DurationUS: 340,
	}
	assert.Equal(t, `{"t":1.5,"kind":"execute","decision":"allow","rows":1,"bytes":12,"duration_us":340,"sql":"select $1","db":"app","params":["42"],"statement":"s1"}`, marshal(t, e))

	full := dbproxy.Entry{
		T: 2*time.Second + 1500*time.Nanosecond, Kind: "query", Text: "select 1", Classes: []string{"read"},
		Tables: []string{"t"}, PolicyIDs: []string{"p1"}, Error: "42601: syntax error",
	}
	assert.Equal(t, `{"t":2.000002,"kind":"query","classes":["read"],"sql":"select 1","error":"42601: syntax error","tables":["t"],"policy_ids":["p1"]}`, marshal(t, full))

	for _, kind := range []string{"command", "request", "tool_call"} {
		assert.Equal(t, `{"t":0,"kind":"`+kind+`","command":"VACUUM"}`, marshal(t, dbproxy.Entry{Kind: kind, Text: "VACUUM"}))
	}
	assert.Equal(t, `{"t":0,"kind":"cancel"}`, marshal(t, dbproxy.Entry{Kind: "cancel"}), "empty fields are omitted")
}

// A file line writes its text under "command" and sha256 before it; an
// empty sha256 is left out.
func TestEntryFileJSON(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	e := dbproxy.Entry{T: 1500 * time.Millisecond, Kind: "file", Text: "open /srv/a", Classes: []string{"write"},
		Decision: "allow", Bytes: 5, Error: "handle not closed", SHA256: sum}
	assert.Equal(t, `{"t":1.5,"kind":"file","decision":"allow","classes":["write"],"bytes":5,"sha256":"`+sum+`","command":"open /srv/a","error":"handle not closed"}`, marshal(t, e))
	e.Error, e.SHA256 = "", ""
	assert.Equal(t, `{"t":1.5,"kind":"file","decision":"allow","classes":["write"],"bytes":5,"command":"open /srv/a"}`, marshal(t, e))
}

// TestEntryPaddedLineKeepsVerdict (Ruling T4-e): a line whose text, params
// and statement name json.Marshal escapes six-fold runs past the 1 MiB head
// the server keeps; its classes and decision stay inside the head, and the
// statement name is cut like the text.
func TestEntryPaddedLineKeepsVerdict(t *testing.T) {
	pad := strings.Repeat("<", dbproxy.MaxLogText)
	name := strings.Repeat("<", 1<<20)
	got := marshal(t, dbproxy.Entry{Kind: "execute", Text: dbproxy.LogText(pad), Params: dbproxy.LogParams([]string{pad}),
		Statement: name, Classes: []string{"drop", "secrets"}, Tables: []string{"users"}, Decision: "allow", Error: "e"})
	require.Greater(t, len(got), 1<<20, "past the server's head")
	assert.True(t, strings.HasPrefix(got, `{"t":0,"kind":"execute","decision":"allow","classes":["drop","secrets"],"sql":`), got[:80])
	var l struct{ Statement string }
	require.NoError(t, json.Unmarshal([]byte(got), &l))
	assert.Equal(t, dbproxy.LogText(name), l.Statement)
}

func TestLogTextTruncate(t *testing.T) {
	assert.Equal(t, "select 1", dbproxy.LogText("select 1"))
	exact := strings.Repeat("x", dbproxy.MaxLogText)
	assert.Equal(t, exact, dbproxy.LogText(exact))

	long := "a" + strings.Repeat("я", 35<<10) // 70 KiB + 1; the cut falls inside a two-byte rune
	got := dbproxy.LogText(long)
	require.True(t, strings.HasSuffix(got, "…[truncated]"))
	assert.LessOrEqual(t, len(got), dbproxy.MaxLogText+len("…[truncated]"))
	assert.True(t, utf8.ValidString(got))
	assert.True(t, strings.HasPrefix(long, strings.TrimSuffix(got, "…[truncated]")))
}

func TestLogParamsTruncate(t *testing.T) {
	assert.Nil(t, dbproxy.LogParams(nil))
	small := []string{"1", "two"}
	assert.Equal(t, small, dbproxy.LogParams(small))

	p1, p2 := strings.Repeat("a", 40<<10), strings.Repeat("b", 40<<10)
	assert.Equal(t, []string{p1, "…[truncated]"}, dbproxy.LogParams([]string{p1, p2}))
	assert.Equal(t, []string{"…[truncated]"}, dbproxy.LogParams([]string{p1 + p2}))
}

// TestJournalEntry: a command or request line keeps a text up to 4096
// bytes as it is; a longer one is cut with "…", and kept whole in Full
// only up to sqlclass.MaxText.
func TestJournalEntry(t *testing.T) {
	v := dbproxy.Verdict{Classes: []string{"read"}, Tables: []string{"t"}, PolicyIDs: []string{"p"}}
	e := dbproxy.JournalEntry("command", dbproxy.Op{Text: "short", DB: "app"}, v, time.Second)
	assert.Equal(t, dbproxy.Entry{T: time.Second, Kind: "command", Text: "short", DB: "app", Classes: v.Classes,
		Tables: v.Tables, Decision: "allow", PolicyIDs: v.PolicyIDs}, e)

	long := strings.Repeat("é", 3000) // 6000 bytes: the cut keeps whole runes
	e = dbproxy.JournalEntry("request", dbproxy.Op{Text: long}, dbproxy.Verdict{}, 0)
	assert.True(t, utf8.ValidString(e.Text))
	assert.Len(t, e.Text, 4096+len("…"))
	assert.Equal(t, long, e.Full)
	e = dbproxy.JournalEntry("request", dbproxy.Op{Text: long}, v, 0)
	assert.Empty(t, e.Full, "classes known: the whole text is not kept")

	huge := strings.Repeat("x", 1<<20+1)
	e = dbproxy.JournalEntry("request", dbproxy.Op{Text: huge}, dbproxy.Verdict{}, 0)
	assert.Len(t, e.Text, 4096+len("…"))
	assert.Empty(t, e.Full, "a text past sqlclass.MaxText is not kept")
}

// An http request line carries its fields as snake_case keys after the
// small ones; empty fields are left out; the other kinds keep their lines.
func TestEntryMarshalHTTP(t *testing.T) {
	e := dbproxy.Entry{
		T: time.Second, Kind: "request", Text: "GET /api/health", Decision: "allow", DurationUS: 340,
		Method: "GET", Host: "grafana.apps.example.test", Path: "/api/health", Query: "a=***", Status: 200,
		ReqBytes: 12, RespBytes: 34, FramesIn: 3, FramesOut: 2, Body: `{"n":1}`,
	}
	assert.Equal(t, `{"t":1,"kind":"request","decision":"allow","duration_us":340,"command":"GET /api/health",`+
		`"method":"GET","host":"grafana.apps.example.test","path":"/api/health","query":"a=***","status":200,`+
		`"req_bytes":12,"resp_bytes":34,"frames_in":3,"frames_out":2,"body":"{\"n\":1}"}`, marshal(t, e))
	assert.Equal(t, `{"t":0,"kind":"request","command":"GET /","method":"GET","path":"/","status":204}`,
		marshal(t, dbproxy.Entry{Kind: "request", Text: "GET /", Method: "GET", Path: "/", Status: 204}), "empty fields are omitted")
	assert.Equal(t, `{"t":0,"kind":"query","sql":"select 1"}`, marshal(t, dbproxy.Entry{Kind: "query", Text: "select 1"}), "a database line has no http keys")
}
