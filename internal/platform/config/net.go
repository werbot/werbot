package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
)

// ParsePrefixes parses comma-separated CIDRs; empty input gives nil. name is the variable the errors name.
func ParsePrefixes(name, s string) ([]netip.Prefix, error) {
	if s == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for part := range strings.SplitSeq(s, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(part))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// httpURL validates an http(s)://host URL and trims the trailing "/".
func httpURL(name, v string) (string, error) {
	if v == "" {
		return "", fmt.Errorf("%s: required", name)
	}
	u, err := url.Parse(v)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s: want http(s)://host, got %q", name, v)
	}
	return strings.TrimSuffix(v, "/"), nil
}

// checkGeoIPURL wants https://, or http:// to a loopback host, and at most
// one "%s". Errors omit the URL: it may hold a token.
func checkGeoIPURL(v string) error {
	if strings.Count(v, "%s") > 1 {
		return errors.New(`WERBOT_GEOIP_URL: at most one "%s"`)
	}
	u, err := url.Parse(strings.Replace(v, "%s", "2006-01", 1))
	if err != nil || u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || !isLoopback(u.Hostname()))) {
		return errors.New("WERBOT_GEOIP_URL: want https://host, or http:// to a loopback host")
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
