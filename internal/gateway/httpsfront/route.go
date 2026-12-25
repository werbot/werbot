package httpsfront

import (
	"net"
	"path"
	"strings"
)

// routeHost is the route of a host with one label under domain.
func (f *Front) routeHost(host, domain string) (Route, error) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	label, ok := appLabel(host, domain)
	if !ok {
		return Route{}, ErrUnknownApp
	}
	return f.route(label)
}

// appLabel is the label of name when name is one label under domain,
// ignoring case.
func appLabel(name, domain string) (string, bool) {
	label, ok := strings.CutSuffix(strings.ToLower(name), "."+domain)
	return label, ok && label != "" && !strings.Contains(label, ".")
}

// namespace reports whether p, once cleaned, is under /.werbot and returns
// the rest of it.
func namespace(p string) (string, bool) {
	p = path.Clean("/" + p)
	if p == "/.werbot" {
		return "", true
	}
	return strings.CutPrefix(p, "/.werbot/")
}
