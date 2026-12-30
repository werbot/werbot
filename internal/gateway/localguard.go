package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

// errLocalTarget is an address that localGuard refuses.
var errLocalTarget = fmt.Errorf("%w: own or database host of the server", ErrTargetNotAllowed)

const (
	// localTargetText is what the user of such a resource reads (localText).
	localTargetText = "This gateway does not open targets on the server's own host or its database host, contact your administrator"
	// localTargetHealth is its health error, for the admins of the organization.
	localTargetHealth = "target is not allowed: own or database host of the server, see WERBOT_LOCAL_POOL_ALLOW_LOOPBACK"
)

// localGuard keeps the embedded gateway (Config.DenyLocalTargets) off the server's
// own host: loopback, link-local (cloud metadata), multicast and unspecified
// addresses, and whatever the server's database hosts resolve to. Other addresses
// of the host and its LAN stay reachable; restrict them with endpoints and bindings.
type localGuard struct {
	deny  bool
	hosts []string // Config.DenyHosts, resolved on every check
}

// dialer is Session.Dial: with deny, every attempt checks its resolved address, so
// a name that resolves (or rebinds) to a refused address is refused too.
func (g localGuard) dialer() func(ctx context.Context, network, address string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if g.deny {
		d.ControlContext = g.control
	}
	return d.DialContext
}

// control is a net.Dialer ControlContext that refuses with errLocalTarget.
func (g localGuard) control(ctx context.Context, _, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %s", errLocalTarget, address)
	}
	return g.allowIPs(ctx, ap.Addr())
}

// allowHost is the check of Open, before StartSession: every address host resolves
// to must pass. A host that does not resolve is left to the dial.
func (g localGuard) allowHost(ctx context.Context, host string) error {
	if !g.deny {
		return nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil //nolint:nilerr // the dial fails the same way and its check still runs
	}
	return g.allowIPs(ctx, ips...)
}

// allowIPs refuses any of ips that is local or an address of the database hosts,
// which it resolves once.
func (g localGuard) allowIPs(ctx context.Context, ips ...netip.Addr) error {
	var own []netip.Addr
	for _, h := range g.hosts {
		as, err := net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		if err != nil { // fail closed: the target could be the database
			return fmt.Errorf("%w: resolve the server database host %s: %w", ErrTargetNotAllowed, h, err)
		}
		for _, a := range as {
			own = append(own, a.Unmap().WithZone(""))
		}
	}
	for _, ip := range ips {
		ip = ip.Unmap().WithZone("")
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
			return fmt.Errorf("%w: %s is a local address", errLocalTarget, ip)
		}
		if slices.Contains(own, ip) {
			return fmt.Errorf("%w: %s is the server database host", errLocalTarget, ip)
		}
	}
	return nil
}

// localText is the user text of a target localGuard refused; "" for any other error.
func localText(err error) string {
	if errors.Is(err, errLocalTarget) {
		return localTargetText
	}
	return ""
}
