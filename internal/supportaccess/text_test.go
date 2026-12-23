package supportaccess

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// TestReadable: a text is what a reader sees of it.
func TestReadable(t *testing.T) {
	for _, text := range []string{"", "Sam", "line\n\tnext\r\nlast", "Жанна Ї", "山田 太郎", "שרה", "Zoe\u0308", "a\u00a0b", "ok ✅ ⚠\ufe0f", "…"} {
		assert.True(t, readable(text), "%q", text)
	}
	for name, text := range map[string]string{"NUL": "a\x00", "escape": "a\x1b[2J", "DEL": "a\x7f", "C1": "a\u009b", "not UTF-8": "a\xff",
		"zero width space": "a\u200b", "joiner": "a\u200db", "soft hyphen": "a\u00adb", "BOM": "\ufeffa", "other direction": "\u202emaS",
		"isolate": "a\u2066b", "tag": "a\U000e0041", "line separator": "a\u2028b", "paragraph separator": "a\u2029b", "private use": "a\ue000",
		"unassigned": "a\u0378", "Hangul filler": "a\u3164", "braille blank": "a\u2800", "only blanks": " \u00a0\n", "only a mark": "\u0301",
		"only a selector": "\ufe0f"} {
		assert.False(t, readable(text), "%s %q", name, text)
	}
}

// TestShownName: a name comes with the login; one that would mislead gives way to it.
func TestShownName(t *testing.T) {
	for name, want := range map[string]string{
		"Anna Evans":              "Anna Evans (aevans)",
		"  Anna Evans ":           "Anna Evans (aevans)",
		"Anna Еvans":              "Anna Еvans (aevans)", // a Cyrillic letter
		"Aevans Anna":             "Aevans Anna (aevans)",
		"":                        "aevans",
		" \u00a0":                 "aevans",
		"AEvans":                  "aevans",
		"Anna\u200b Evans":        "aevans",
		"\u3164":                  "aevans",
		"Anna\nEvans":             "aevans",
		"Anna\tEvans":             "aevans",
		"Anna\rEvans":             "aevans",
		"Boss (boss)":             "aevans",
		"Boss (":                  "aevans",
		"Boss)":                   "aevans",
		"Boss （boss）":             "aevans",
		"Boss（":                   "aevans",
		"Boss）":                   "aevans",
		"Anna <A@x.example.test>": "aevans",
		"a＠x.example.test":        "aevans",
	} {
		assert.Equal(t, want, shownName(dbq.LockRequesterRow{Login: "aevans", Name: name, Email: "a@x.example.test"}), "%q", name)
	}
}
