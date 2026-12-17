package httpproxy

import (
	"net/url"
	"strings"
)

// CanonicalPath is the one form of the escaped request path raw that the
// gateway checks and the upstream receives: decoded once, without a
// fragment, doubled slashes collapsed, "." and ".." resolved, a trailing
// slash kept; "" is "/". ok is false for a path two parsers could read
// differently: one that does not start with "/", an encoded separator, a
// backslash, a control character, a "%" or "#" left after the decode
// (double encoding, an encoded fragment separator), a bad escape or ".."
// above the root.
func CanonicalPath(raw string) (path string, ok bool) {
	if raw == "" {
		return "/", true
	}
	if raw[0] != '/' || strings.Contains(strings.ToLower(raw), "%2f") {
		return "", false
	}
	raw, _, _ = strings.Cut(raw, "#")
	p, err := url.PathUnescape(raw)
	if err != nil {
		return "", false
	}
	if strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' || r == '%' || r == '#' }) {
		return "", false
	}
	return resolve(p)
}

// resolve removes empty and "." segments of p and applies "..": false
// when ".." climbs above the root. p starts with "/".
func resolve(p string) (string, bool) {
	segs := strings.Split(p[1:], "/")
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		switch s {
		case "", ".":
		case "..":
			if len(out) == 0 {
				return "", false
			}
			out = out[:len(out)-1]
		default:
			out = append(out, s)
		}
	}
	res := "/" + strings.Join(out, "/")
	if last := segs[len(segs)-1]; len(out) > 0 && (last == "" || last == "." || last == "..") {
		res += "/"
	}
	return res, true
}
