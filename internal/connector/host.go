package connector

import (
	"errors"
	"net/netip"
	"regexp"
	"strings"
	"unicode"

	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
)

var labelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidLabel reports whether s is one lowercase DNS label, the form of the
// subdomain of a resource under the apps domain.
func ValidLabel(s string) bool { return labelRe.MatchString(s) }

// ValidHost reports whether h is a bare hostname or IP: 1–253 bytes, no spaces,
// slashes, brackets or control characters; a colon only in an unzoned IPv6 literal.
func ValidHost(h string) bool {
	if h == "" || len(h) > 253 || strings.ContainsAny(h, " /[]") || strings.ContainsFunc(h, unicode.IsControl) {
		return false
	}
	if strings.Contains(h, ":") {
		a, err := netip.ParseAddr(h)
		return err == nil && a.Zone() == ""
	}
	return true
}

// MaxLogin is the default login length cap in bytes.
const MaxLogin = 64

// ValidLogin reports whether l is a login of at most limit bytes without spaces or control characters.
func ValidLogin(l string, limit int) bool {
	return len(l) <= limit && !strings.Contains(l, " ") && !strings.ContainsFunc(l, unicode.IsControl)
}

// CheckPorts converts wire ranges and validates them with ValidatePorts.
func CheckPorts(ps []*connectorv1.PortRange) ([]PortRange, error) {
	rs, err := PortsFromProto(ps)
	if err != nil {
		return nil, err
	}
	return rs, ValidatePorts(rs)
}

// HostPortEndpoint is the Endpoint of a database at host and port; port 0
// is def.
func HostPortEndpoint(host string, port uint32, def uint16) Endpoint {
	p := uint16(port) //nolint:gosec // Validate caps the port at 65535 (ValidTarget)
	if p == 0 {
		p = def
	}
	return Endpoint{Host: host, Ports: []PortRange{{Port: p}}}
}

// ValidTarget checks the host (ValidHost) and *port (at most 65535) of a
// database config of type typ and sets *port to def when it is 0. The error
// names the invalid field.
func ValidTarget(typ, host string, port *uint32, def uint32) error {
	if !ValidHost(host) {
		return errors.New(typ + ": invalid host")
	}
	if *port > 65535 {
		return errors.New(typ + ": invalid port")
	}
	if *port == 0 {
		*port = def
	}
	return nil
}
