package export

import (
	"errors"
	"net/netip"
	"net/url"
)

// The sink network policy (dialer, TLS, HTTP client) is sdkaudit's; this
// file keeps the URL rules of the webhook and OTLP kinds.

var (
	errPlaintext = errors.New("plain-text sinks are allowed only on a loopback host")
	errURL       = errors.New("sink url must be https://host or http:// to a loopback host")
)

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
