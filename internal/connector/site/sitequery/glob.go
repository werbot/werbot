package sitequery

import (
	"regexp"
	"strings"
)

// compileGlob compiles a path glob: "**" is any text, "*" any text without
// "/", "{a,b}" either. An exact glob matches only as written. For any other,
// letter case and a trailing slash do not matter, and one ending in "/**"
// matches its root too: an application may answer all of them with the same
// page, so none may get a softer class. A read rule is exact for the same
// reason.
func compileGlob(glob string, exact bool) (*regexp.Regexp, error) {
	head, flags, tail := glob, "(?s)", ""
	if !exact {
		flags, tail = "(?is)", "/?"
		if root, ok := strings.CutSuffix(glob, "/**"); ok {
			head, tail = root, "(?:/.*)?/?"
		}
	}
	var b strings.Builder
	b.WriteString(flags + "^")
	depth := 0
	for i := 0; i < len(head); i++ {
		switch {
		case head[i] != '*':
			b.WriteString(globChar(head[i:i+1], &depth))
		case strings.HasPrefix(head[i:], "**"):
			b.WriteString(".*")
			i++
		default:
			b.WriteString("[^/]*")
		}
	}
	b.WriteString(tail + "$")
	return regexp.Compile(b.String())
}

// globChar is one byte of a glob but "*"; depth counts the open braces. An
// unmatched brace leaves a group regexp.Compile refuses.
func globChar(c string, depth *int) string {
	switch {
	case c == "{":
		*depth++
		return "(?:"
	case c == "}":
		*depth--
		return ")"
	case c == "," && *depth > 0:
		return "|"
	}
	return regexp.QuoteMeta(c)
}
