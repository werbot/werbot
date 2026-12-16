package safehttp

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Allow is the operator's list (WERBOT_SAFEHTTP_ALLOW) of the private
// addresses that module clients (sdk.Host.SafeHTTP) may dial. The zero
// value allows none.
type Allow struct {
	Prefixes []netip.Prefix // a dialed address inside one passes
	Hosts    []string       // a dial to one of these URL hosts skips the special-address check
}

// NewAllowClient is NewClient whose dialer also passes a special address
// that a lists: any address of a dial to a host of a.Hosts (compared
// ignoring case with the host of the URL), or an address inside a.Prefixes.
// Link-local, unspecified and multicast addresses stay refused even when
// listed. Allow{} gives the checks of NewClient.
func NewAllowClient(timeout time.Duration, a Allow) *http.Client {
	strict := &net.Dialer{Timeout: timeout, Control: refuseUnless(a.listed)}
	lifted := &net.Dialer{Timeout: timeout, Control: refuseUnless(listable)}
	return newClient(timeout, func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err == nil && slices.ContainsFunc(a.Hosts, func(h string) bool { return strings.EqualFold(h, host) }) {
			return lifted.DialContext(ctx, network, addr)
		}
		return strict.DialContext(ctx, network, addr)
	})
}

// listed reports whether ip may be dialed because a network of a holds it.
func (a Allow) listed(ip netip.Addr) bool {
	return listable(ip) && slices.ContainsFunc(a.Prefixes, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// metadata is the cloud metadata addresses outside link-local: AWS IPv6
// (fd00:ec2::254) and Alibaba Cloud (100.100.100.200).
var metadata = []netip.Addr{netip.MustParseAddr("fd00:ec2::254"), netip.MustParseAddr("100.100.100.200")}

// listable reports whether the operator's list may allow ip: never a
// link-local, cloud metadata, unspecified or multicast address.
func listable(ip netip.Addr) bool {
	return !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() && !ip.IsMulticast() && !slices.Contains(metadata, ip)
}
