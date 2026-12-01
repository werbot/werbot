package export

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
)

// Sinks are dialed by the server to addresses an org admin names. Loopback
// and private addresses stay allowed (local collectors, LAN SIEMs); the
// dialer refuses only what is never a sink: unspecified, link-local (cloud
// metadata at 169.254.169.254) and multicast addresses.

var (
	errPlaintext = errors.New("plain-text sinks are allowed only on a loopback host")
	errURL       = errors.New("sink url must be https://host or http:// to a loopback host")
)

// newDialer is the one dialer of every sink kind; Control sees the address
// after DNS, so a name resolving to a refused address is refused too.
func newDialer() *net.Dialer {
	return &net.Dialer{Timeout: deliveryTimeout, Control: refuseSpecial}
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
func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// httpURL parses a webhook or OTLP url: https, or http to a loopback host.
func httpURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errURL
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return nil, errPlaintext
	}
	return u, nil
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

// newHTTPClient is the client of webhook and OTLP sinks: the sink dialer,
// no proxy (the dial check would see the proxy), no redirects, a new
// connection per request (a sink is opened per export run, so pooled
// connections would outlive it).
func newHTTPClient(tc *tls.Config) *http.Client {
	return &http.Client{
		Timeout: deliveryTimeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         newDialer().DialContext,
			TLSClientConfig:     tc,
			TLSHandshakeTimeout: deliveryTimeout,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
