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
	label, ok := strings.CutSuffix(strings.ToLower(host), "."+domain)
	if !ok || label == "" || strings.Contains(label, ".") {
		return Route{}, ErrUnknownApp
	}
	return f.route(label)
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
