package config

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/werbot/werbot/internal/platform/safehttp"
)

// hostName is a DNS host name: dot-separated labels of letters, digits and
// inner hyphens, 63 characters at most each.
var hostName = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// safeHTTPAllow parses WERBOT_SAFEHTTP_ALLOW: comma-separated CIDRs, IP
// addresses (one-address networks) and host names (lower-cased) whose
// private addresses module clients may dial; empty allows none. Any other
// entry is an error naming the variable.
func safeHTTPAllow(v string) (safehttp.Allow, error) {
	var a safehttp.Allow
	if v == "" {
		return a, nil
	}
	for part := range strings.SplitSeq(v, ",") {
		s := strings.TrimSpace(part)
		if p, err := netip.ParsePrefix(s); err == nil {
			a.Prefixes = append(a.Prefixes, p)
		} else if ip, err := netip.ParseAddr(s); err == nil && ip.Zone() == "" {
			a.Prefixes = append(a.Prefixes, netip.PrefixFrom(ip, ip.BitLen()))
		} else if hostName.MatchString(s) {
			a.Hosts = append(a.Hosts, strings.ToLower(s))
		} else {
			return safehttp.Allow{}, fmt.Errorf("WERBOT_SAFEHTTP_ALLOW: %q is not a CIDR, IP address or host name", s)
		}
	}
	return a, nil
}
