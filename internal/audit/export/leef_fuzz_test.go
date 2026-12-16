package export

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// leefKeys are the attribute keys FormatLEEF writes.
var leefKeys = map[string]bool{
	"devTime": true, "cat": true, "sev": true, "eventId": true, "action": true, "werbotCategory": true, "orgId": true,
	"usrName": true, "src": true, "resource": true, "targetType": true, "targetId": true, "sessionId": true,
	"agent": true, "decision": true, "msg": true,
}

// FuzzLEEF: whatever the version, class name, action, login, agent and query
// text hold, the line is valid UTF-8 without CR or LF, its first 6 unescaped
// "|" split a header whose fields unescape to the inputs and end with the
// x09 delimiter, and the rest is TAB-separated key=value pairs of known keys.
func FuzzLEEF(f *testing.F) {
	f.Add("1.0.0", "authorize_session", "session.deny", "alice", "claude", "SELECT 1")
	f.Add("1|0\\\t\r\n", "a\tb|c", "x=y\tz", "line\nbreak\r", "a\x00b", "\xff\xfe|\\")
	f.Add(`\|`, `\`, `\\n`, "\t", "=", "é ")
	f.Fuzz(func(t *testing.T, version, class, action, login, agent, text string) {
		classify := func(Native) (string, int, int, error) { return class, 3003, 1, nil }
		for _, q := range []*NativeQuery{nil, {Kind: "query", Text: text, Decision: login}} {
			n := testNative(action)
			n.Actor.Login, n.Actor.Agent, n.Query = login, agent, q
			n.Data = map[string]any{text: agent}
			r, err := FormatLEEF(version, classify)(n, nil)
			if err != nil {
				t.Fatal(err)
			}
			checkLEEF(t, string(r.Body), []string{"LEEF:2.0", "Werbot", "Werbot", leefValue(version), "3003-1", "x09"})
		}
	})
}

// checkLEEF checks the framing of s and its header fields against want.
func checkLEEF(t *testing.T, s string, want []string) {
	t.Helper()
	if !utf8.ValidString(s) || strings.ContainsAny(s, "\r\n") {
		t.Fatalf("invalid UTF-8 or raw line break in %q", s)
	}
	bars := unescapedIndexes(s, '|')
	if len(bars) < 6 {
		t.Fatalf("header has %d separators: %q", len(bars), s)
	}
	parts := splitAt(s, bars[:6])
	for i, w := range want {
		if got := strings.NewReplacer(`\\`, `\`, `\|`, `|`).Replace(parts[i]); got != w {
			t.Fatalf("header field %d = %q, want %q: %q", i, got, w, s)
		}
	}
	for _, kv := range strings.Split(parts[6], "\t") {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || !leefKeys[k] {
			t.Fatalf("attribute %q is not a known key=value pair: %q", kv, s)
		}
	}
}
