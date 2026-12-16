package relay

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// FuzzModeratorText: parseModeratorText never panics; an accepted text is
// valid JSON of at most 1 KiB and gives a known command with a reason of at
// most 256 characters.
func FuzzModeratorText(f *testing.F) {
	for _, s := range []string{`{"type":"pause","reason":"x"}`, `{"type":"resume"}`, `{"type":"terminate","reason":""}`,
		`{"type":"start"}`, `{"type":"pause","type":"resume"}`, `{"type":"pause","user":"a"}`, `{"type":1}`, `{`, `[]`, ``,
		`{"type":"pause","reason":"` + strings.Repeat("é", 257) + `"}`, `{"type":"pause"} {}`, `{"reason":"x","type":"pause"}`, `{"type":"pause"}x`, `{"type":"pause"}]`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		c, ok := parseModeratorText(b)
		if !ok {
			if c != nil {
				t.Fatalf("refused text returned %v", c)
			}
			return
		}
		if !acceptable(b, c) {
			t.Fatalf("parseModeratorText(%q) = %v", b, c)
		}
	})
}

// acceptable reports whether text b may give the moderator command c.
func acceptable(b []byte, c *gatewayv1.ModeratorCommand) bool {
	return len(b) <= maxModeratorText && json.Valid(b) && moderatorCommands[c.GetType()] &&
		utf8.RuneCountInString(c.GetReason()) <= maxModeratorReason && c.GetUser() == "" && c.GetModerators() == 0 && c.GetState() == ""
}
