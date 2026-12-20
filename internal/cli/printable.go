package cli

import (
	"strings"
	"unicode"
)

// printable replaces every rune a terminal would act on or hide (tab, newline,
// escape, direction marks, unassigned code points) with "?", so a name that
// the server holds for someone else cannot add a row or draw over the screen.
// JSON output keeps the exact text.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}
