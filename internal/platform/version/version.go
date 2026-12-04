// Package version holds build metadata, set via -ldflags -X.
package version

import "fmt"

// Build metadata; defaults apply to non-release builds.
var (
	Version   = "dev"
	Commit    = "none"
	BuildDate = "unknown"
)

// String is the one-line version banner printed by `version`.
func String() string {
	return fmt.Sprintf("werbot %s (commit %s, built %s)", Version, Commit, BuildDate)
}
