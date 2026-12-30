// Package nextpath checks the path a login flow returns to.
package nextpath

import "strings"

// Safe mirrors web/src/lib/next.ts: a path from the root of this origin
// without "//", "/\" or control characters; anything else is "/".
func Safe(s string) string {
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/\\") ||
		strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "/"
	}
	return s
}
