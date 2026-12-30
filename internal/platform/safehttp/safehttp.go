// Package safehttp is the HTTP client for URLs that outside parties name
// (client metadata documents, upstream MCP servers, module calls): it never
// connects to a special-purpose address (RFC 6890) that the operator did not
// list for module clients (NewAllowClient), never uses a proxy from the
// environment and never follows a redirect.
package safehttp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

// MaxHeaderBytes is the most that a client of this package reads of the headers of an
// answer: the default of net/http, 10 MiB, takes up to 170 MiB of memory.
const MaxHeaderBytes = 64 << 10

// NewClient returns a client whose dialer refuses SpecialAddr on the address
// it actually connects to (after DNS, so a name that resolves differently
// between calls is checked each time), with no proxy (the check would see
// the proxy's address instead), TLS 1.2 or later, and redirects returned to
// the caller as is. timeout bounds the dial, the handshake and the whole
// request.
func NewClient(timeout time.Duration) *http.Client {
	return newClient(timeout, (&net.Dialer{Timeout: timeout, Control: refuse}).DialContext)
}

// NewStreamClient is NewClient without a total limit, for bodies of any size:
// connect bounds the dial, the TLS handshake and the wait for the response
// headers once the request is sent. The caller bounds the rest with its context.
func NewStreamClient(connect time.Duration) *http.Client {
	c := newClient(0, (&net.Dialer{Timeout: connect, Control: refuse}).DialContext)
	t := c.Transport.(*http.Transport)
	t.TLSHandshakeTimeout, t.ResponseHeaderTimeout = connect, connect
	t.IdleConnTimeout = 90 * time.Second // a host that keeps the connection open
	t.MaxIdleConnsPerHost = 10           // as the client of the AWS SDK: an export reads 8 chunks at once, the default keeps 2
	return c
}

// newClient is the client of NewClient and NewAllowClient with dial as its
// transport's DialContext.
func newClient(timeout time.Duration, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            dial,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:    timeout,
			ForceAttemptHTTP2:      true,
			MaxResponseHeaderBytes: MaxHeaderBytes,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ErrAddressNotAllowed wraps the refusal of an address about to be dialed.
var ErrAddressNotAllowed = errors.New("is not allowed")

// refuse is the net.Dialer.Control of NewClient: an unparsable or special
// address is refused.
var refuse = refuseUnless(func(netip.Addr) bool { return false })

// refuseUnless returns a net.Dialer.Control: address is the IP and port
// about to be dialed; an unparsable address is refused, and a special one
// unless allow passes it (unmapped, without zone).
func refuseUnless(allow func(netip.Addr) bool) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("address %q is not an IP address: %w", address, err)
		}
		if ip := ap.Addr().Unmap().WithZone(""); SpecialAddr(ip) && !allow(ip) {
			return fmt.Errorf("address %s %w", ip, ErrAddressNotAllowed)
		}
		return nil
	}
}

// special is every special-purpose block (RFC 6890 and its updates) that
// the netip predicates below do not cover.
var special = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

var specialKinds = []func(netip.Addr) bool{
	netip.Addr.IsUnspecified, netip.Addr.IsLoopback, netip.Addr.IsPrivate,
	netip.Addr.IsLinkLocalUnicast, netip.Addr.IsLinkLocalMulticast,
	netip.Addr.IsInterfaceLocalMulticast, netip.Addr.IsMulticast,
}

// SpecialAddr reports whether a (IPv4-mapped addresses unmapped first) is
// not a public unicast address: unspecified, loopback, private, link-local,
// multicast or one of the special blocks. An invalid address is special.
func SpecialAddr(a netip.Addr) bool {
	if !a.IsValid() {
		return true
	}
	a = a.Unmap().WithZone("")
	return slices.ContainsFunc(specialKinds, func(is func(netip.Addr) bool) bool { return is(a) }) ||
		slices.ContainsFunc(special, func(p netip.Prefix) bool { return p.Contains(a) })
}
