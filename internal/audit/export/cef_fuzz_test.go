package export

import (
	"strings"
	"testing"
)

// cefKeys are the extension keys FormatCEF writes.
var cefKeys = map[string]bool{
	"rt": true, "externalId": true, "cat": true, "cs1Label": true, "cs1": true, "suser": true, "suid": true, "src": true,
	"cs2Label": true, "cs2": true, "cs3Label": true, "cs3": true, "act": true, "msg": true,
}

// FuzzCEFEscape: whatever the action, login, agent, data and query text hold,
// the first 7 unescaped "|" split a header whose fields unescape to the
// inputs, and every unescaped "=" of the extension follows a key.
func FuzzCEFEscape(f *testing.F) {
	f.Add("session.deny", "alice", "claude", "SELECT 1")
	f.Add(`a|b\`, "x=y", "a b=c", "line\nbreak\r= | \\")
	f.Add(`\|`, `\=`, `\`, `\\n`)
	f.Fuzz(func(t *testing.T, action, login, agent, text string) {
		for _, q := range []*NativeQuery{nil, {Kind: "query", Text: text, Decision: login}} {
			n := testNative(action)
			n.Actor.Login, n.Actor.Agent, n.Query = login, agent, q
			n.Data = map[string]any{text: agent}
			e := testEvent(t, n)
			r, err := FormatCEF(agent)(e, nil)
			if err != nil {
				t.Fatal(err)
			}
			p, _ := ParseNative(e) // JSON replaced invalid UTF-8 of the action
			checkCEF(t, string(r.Body), []string{"CEF:0", "Werbot", "Werbot", agent, nameOf(p), nameOf(p)})
		}
	})
}

// checkCEF checks the header fields of s against want and that the
// extension has no unescaped "=" inside a value.
func checkCEF(t *testing.T, s string, want []string) {
	t.Helper()
	if strings.ContainsAny(s, "\r\n") {
		t.Fatalf("raw line break in %q", s)
	}
	bars := unescapedIndexes(s, '|')
	if len(bars) < 7 {
		t.Fatalf("header has %d separators: %q", len(bars), s)
	}
	parts := splitAt(s, bars[:7])
	for i, w := range want {
		if got := unescapeCEF(parts[i]); got != w {
			t.Fatalf("header field %d = %q, want %q: %q", i, got, w, s)
		}
	}
	ext := parts[7]
	for _, at := range unescapedIndexes(ext, '=') {
		start := strings.LastIndexByte(ext[:at], ' ') + 1
		if !cefKeys[ext[start:at]] {
			t.Fatalf("unescaped '=' inside a value: %q", ext)
		}
	}
}

// splitAt splits s at the separator positions at.
func splitAt(s string, at []int) []string {
	var parts []string
	last := 0
	for _, i := range at {
		parts = append(parts, s[last:i])
		last = i + 1
	}
	return append(parts, s[last:])
}

// unescapedIndexes are the positions of sep in s that no backslash escapes.
func unescapedIndexes(s string, sep byte) []int {
	var at []int
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case sep:
			at = append(at, i)
		}
	}
	return at
}
