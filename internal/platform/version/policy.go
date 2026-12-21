package version

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// Status is how the server rates a gateway version.
type Status string

// Values of Status.
const (
	StatusOK          Status = "ok"
	StatusDeprecated  Status = "deprecated"
	StatusUnsupported Status = "unsupported"
)

// GatewayPolicy decides which gateway versions a server accepts: the two
// previous minors of the server plus its own. The zero value is off.
type GatewayPolicy struct {
	min [3]int
	// next is (server major, server minor - 1, 0): the default minimum of the
	// next server minor. Zero without a parsable server version.
	next [3]int
	on   bool
}

// NewGatewayPolicy builds the policy of a server. A parsable override is the
// minimum; otherwise a parsable server gives (major, max(minor-2, 0), 0).
// A dev build of the server without override turns the policy off. The
// server version also fixes what is deprecated, see Status.
//
// ponytail: at server major+1 the minimum becomes (major+1).0.0 and every
// older gateway is refused at once; the release that raises the major decides.
func NewGatewayPolicy(server, override string) GatewayPolicy {
	p := GatewayPolicy{}
	srv, srvOK := parse(server)
	if srvOK {
		p = GatewayPolicy{min: [3]int{srv[0], max(srv[1]-2, 0), 0}, next: [3]int{srv[0], srv[1] - 1, 0}, on: true}
	}
	if v, ok := parse(override); ok {
		p.min, p.on = v, true
	}
	return p
}

// Min is the minimum gateway version, "1.3" at patch 0 and "1.4.3" otherwise;
// empty when the policy is off.
func (p GatewayPolicy) Min() string {
	switch {
	case !p.on:
		return ""
	case p.min[2] == 0:
		return fmt.Sprintf("%d.%d", p.min[0], p.min[1])
	}
	return fmt.Sprintf("%d.%d.%d", p.min[0], p.min[1], p.min[2])
}

// Status rates a gateway version. An unparsable version or one below the
// minimum is unsupported while the policy is on. An accepted version is
// deprecated when it is below (server major, server minor - 1, 0), the
// default minimum of the next server minor; every other accepted version,
// also one newer than the server, is ok. Without a parsable server version
// nothing is deprecated.
func (p GatewayPolicy) Status(gateway string) Status {
	if !p.on {
		return StatusOK
	}
	v, ok := parse(gateway)
	switch {
	case !ok || slices.Compare(v[:], p.min[:]) < 0:
		return StatusUnsupported
	case slices.Compare(v[:], p.next[:]) < 0:
		return StatusDeprecated
	}
	return StatusOK
}

// Check returns FailedPrecondition for an unsupported gateway version.
func (p GatewayPolicy) Check(gateway string) error {
	if p.Status(gateway) != StatusUnsupported {
		return nil
	}
	return fmt.Errorf("gateway version %s unsupported, minimum %s: %w", short(gateway), p.Min(), apperr.ErrFailedPrecondition)
}

// short is major.minor of a parsable version, "unknown" when empty, else as is.
func short(v string) string {
	if p, ok := parse(v); ok {
		return fmt.Sprintf("%d.%d", p[0], p[1])
	}
	if v == "" {
		return "unknown"
	}
	return v
}

// parse reads an optional "v", three non-negative numbers and drops a
// "-pre" or "+build" suffix.
func parse(v string) ([3]int, bool) {
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	var out [3]int
	if len(parts) != len(out) {
		return out, false
	}
	for i, s := range parts {
		n, err := strconv.ParseUint(s, 10, 31)
		if err != nil {
			return out, false
		}
		out[i] = int(n)
	}
	return out, true
}
