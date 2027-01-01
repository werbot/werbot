package compat

import (
	"cmp"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/platform/version"
)

// devVersion is what a server reports when make compat did not build it with
// a release number (COMPAT_SERVER_VERSION): it has no version policy then.
const devVersion = "dev"

// statusOfRank is the version_status of a gateway N-rank minors behind a
// server of this tree: N-1 is current, N-2 is accepted but the next server
// minor refuses it (Ruling T2-a).
var statusOfRank = map[int]string{1: "ok", 2: "deprecated"}

// serverVersion is COMPAT_SERVER_VERSION, the version the server of this tree
// was built with; "dev" when unset (compat-ee).
func serverVersion() string {
	return cmp.Or(os.Getenv("COMPAT_SERVER_VERSION"), devVersion)
}

// parseRank reads COMPAT_RANK: 1 (N-1) when empty, else 1 or 2.
func parseRank(s string) (int, error) {
	if s == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(s)
	if _, ok := statusOfRank[n]; err != nil || !ok {
		return 0, fmt.Errorf("COMPAT_RANK %q: want 1 or 2", s)
	}
	return n, nil
}

// majorMinor of "v1.2.0" is "1.2": the form of a refusal text.
func majorMinor(v string) string {
	parts := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	return strings.Join(parts[:min(len(parts), 2)], ".")
}

// defaultMinimum is the oldest minor a server of this version accepts without
// an override: two minors behind its own ("1.3.0" gives "1.1").
func defaultMinimum(server string) (string, error) {
	var major, minor int
	if _, err := fmt.Sscanf(strings.TrimPrefix(server, "v"), "%d.%d", &major, &minor); err != nil {
		return "", fmt.Errorf("server version %q: %w", server, err)
	}
	return fmt.Sprintf("%d.%d", major, max(minor-2, 0)), nil
}

// relaySince is the first release whose gateways serve the SSH relay (the ssh-relay capability).
const relaySince = "1.3.0"

// predatesRelay reports whether a gateway of this version is older than relaySince. It goes by the
// version, not by what the gateway reports: an old gateway that reports the relay is a fault to find.
func predatesRelay(gateway string) bool {
	return version.NewGatewayPolicy(relaySince, relaySince).Check(gateway) != nil
}

// refusal is the text of a refused gateway version.
func refusal(gateway, minimum string) string {
	return fmt.Sprintf("gateway version %s unsupported, minimum %s", majorMinor(gateway), majorMinor(minimum))
}
