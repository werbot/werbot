package audit

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// Sinks are dialed by the server to addresses an org admin names. Loopback
// and private addresses stay allowed (local collectors, LAN SIEMs); the
// dialer refuses only what is never a sink: unspecified, link-local (cloud
// metadata at 169.254.169.254) and multicast addresses.

// newDialer is the one dialer of every sink kind; Control sees the address
// after DNS, so a name resolving to a refused address is refused too.
func newDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, Control: refuseSpecial}
}

// refuseSpecial is the net.Dialer.Control: address is the IP and port about
// to be dialed.
func refuseSpecial(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("sink address %q is not an IP address", address)
	}
	a := ap.Addr().Unmap().WithZone("")
	if a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsMulticast() {
		return fmt.Errorf("sink address %s is not allowed", a)
	}
	return nil
}

// isLoopback reports whether host is localhost, 127.0.0.0/8 or ::1.
// It twins isLoopback in internal/audit/export: sdk may not import internal
// and deliberately does not export it (sdk v1 is frozen).
func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// tlsConfig is TLS 1.2 or later with caPEM as the only roots when set.
func tlsConfig(caPEM string) (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12}
	if caPEM != "" {
		c.RootCAs = x509.NewCertPool()
		if !c.RootCAs.AppendCertsFromPEM([]byte(caPEM)) {
			return nil, errors.New("ca_pem holds no certificate")
		}
	}
	return c, nil
}

// HTTPClient is the client of HTTP sink kinds: the sink dialer, TLS 1.2 or
// later with caPEM as the only roots when set (system roots when empty), no
// proxy (the dial check would see the proxy), a redirect returned as the
// 3xx answer, a new connection per request. timeout bounds the dial, the
// TLS handshake and each request.
func HTTPClient(caPEM string, timeout time.Duration) (*http.Client, error) {
	tc, err := tlsConfig(caPEM)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         newDialer(timeout).DialContext,
			TLSClientConfig:     tc,
			TLSHandshakeTimeout: timeout,
			DisableKeepAlives:   true,
			// The default, 10 MiB, takes up to 170 MiB of memory.
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       timeout,
	}, nil
}
