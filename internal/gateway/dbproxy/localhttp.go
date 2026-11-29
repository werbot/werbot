package dbproxy

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// errBrowser refuses a request a browser sent.
var errBrowser = errors.New("werbot: browser requests are not allowed")

// browserHeaders are the request headers only browsers send: a cross-site
// request carries them.
var browserHeaders = []string{"Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode"}

// CheckLocalHTTP refuses a request to the local HTTP port of a database
// session (werbot connect) that a web page could have made the browser of
// the user's computer send, before it reaches the database with the
// session's credential: one carrying Origin, Sec-Fetch-Site or
// Sec-Fetch-Mode (a cross-site request), or whose Host is not localhost, an
// IP literal or a name under .werbot (DNS rebinding; werbot connect --vnet
// sends those names and addresses). The port of Host is not checked: the
// gateway does not know the client's local port; case does not matter.
func CheckLocalHTTP(r *http.Request) error {
	for _, h := range browserHeaders {
		if _, ok := r.Header[h]; ok {
			return errBrowser
		}
	}
	host := hostName(r.Host)
	if !localHost(host) {
		return errors.New("werbot: host " + host + " is not allowed")
	}
	return nil
}

// hostName is host without its port and IPv6 brackets.
func hostName(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}

// localHost reports whether a Host name is localhost, an IP literal or a
// name under .werbot.
func localHost(name string) bool {
	if _, err := netip.ParseAddr(name); err == nil {
		return true
	}
	name = strings.ToLower(name)
	return name == "localhost" || len(name) > len(".werbot") && strings.HasSuffix(name, ".werbot")
}
