package httpproxy

import (
	"net/http"
	"strings"

	"github.com/werbot/werbot/internal/connector/site"
)

// DefaultStrip are the request headers an upstream may trust as identity
// or routing set by a proxy; the client's copies never reach it. A name
// ending in "*" is a prefix.
var DefaultStrip = []string{
	"X-Forwarded-*", "Forwarded", "X-Real-Ip", "X-Webauth-*", "Remote-User*", "X-Remote-User*",
	"X-Werbot-*", "Werbot-Token", "X-Pomerium-*", "Cf-Access-*", "Es-Security-Runas-User",
	"Es-Client-Authentication", "X-Pgadmin-Webserver-Secret", "X-Auth-Request-*", "Proxy-Authorization",
}

// Strip deletes from h every header named in DefaultStrip or extra,
// ignoring case and reading "_" as "-".
func Strip(h http.Header, extra []string) {
	for k := range h {
		if matchesAny(k, DefaultStrip) || matchesAny(k, extra) {
			delete(h, k)
		}
	}
}

// matchesAny reports whether the header name k matches a pattern of list.
func matchesAny(k string, list []string) bool {
	for _, p := range list {
		if matchName(k, p) {
			return true
		}
	}
	return false
}

// matchName compares a header name with a pattern ("*" at the end: a
// prefix), ignoring case and reading "_" as "-".
func matchName(k, pattern string) bool {
	prefix := strings.HasSuffix(pattern, "*")
	if prefix {
		pattern = pattern[:len(pattern)-1]
		if len(k) < len(pattern) {
			return false
		}
		k = k[:len(pattern)]
	}
	if len(k) != len(pattern) {
		return false
	}
	for i := range len(k) {
		if fold(k[i]) != fold(pattern[i]) {
			return false
		}
	}
	return true
}

// fold is c in lower case with "_" as "-".
func fold(c byte) byte {
	switch {
	case c == '_':
		return '-'
	case 'A' <= c && c <= 'Z':
		return c + 'a' - 'A'
	}
	return c
}

// rewriteCookies joins the Cookie headers of h into one without the
// gateway's cookies and the pairs named in add, then appends add (the
// pairs of a cookie credential); no pair left: no Cookie header.
func rewriteCookies(h http.Header, add []*http.Cookie) {
	var kept []string
	for _, line := range h.Values("Cookie") {
		for pair := range strings.SplitSeq(line, ";") {
			name, _, _ := strings.Cut(pair, "=")
			if pair = strings.TrimSpace(pair); pair != "" && !site.ReservedCookieName(strings.TrimSpace(name)) && !named(add, strings.TrimSpace(name)) {
				kept = append(kept, pair)
			}
		}
	}
	for _, c := range add {
		kept = append(kept, c.String())
	}
	if len(kept) == 0 {
		h.Del("Cookie")
		return
	}
	h.Set("Cookie", strings.Join(kept, "; "))
}

// named reports whether a cookie of cs has name.
func named(cs []*http.Cookie, name string) bool {
	for _, c := range cs {
		if c.Name == name {
			return true
		}
	}
	return false
}

// dropWerbotSetCookies removes the upstream's Set-Cookie lines that name a
// gateway cookie.
func dropWerbotSetCookies(h http.Header) {
	lines := h.Values("Set-Cookie")
	if len(lines) == 0 {
		return
	}
	kept := lines[:0:0]
	for _, l := range lines {
		if name, _, _ := strings.Cut(l, "="); !site.ReservedCookieName(name) { // header values arrive trimmed
			kept = append(kept, l)
		}
	}
	if len(kept) == 0 {
		h.Del("Set-Cookie")
		return
	}
	h["Set-Cookie"] = kept
}
