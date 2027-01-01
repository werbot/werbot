// Package hotbudget holds the time budgets of make bench-hot that are wider on
// the machines of GitHub. Only tests use it.
package hotbudget

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// Budget is a limit on our own server and one on a machine of GitHub.
type Budget struct{ own, github time.Duration }

var (
	// InOrg is the time dbx.InOrg may add to a plain BEGIN at p99 (spec 13
	// §4.1). In 14 runs on GitHub the best of 3 was 18 to 60 µs. InOrg with one
	// more round trip was over 75 µs in 12 of 12 tries on our server.
	InOrg = Budget{50 * time.Microsecond, 75 * time.Microsecond}
	// MaskJSON is the time httpproxy.MaskJSON may take for an answer of 16 KiB
	// (D §17). In 14 runs on GitHub the best of 3 was 88 to 161 µs.
	MaskJSON = Budget{150 * time.Microsecond, 200 * time.Microsecond}
)

// Limit is the limit for the machine that HOT_RUNNER names: our own server when
// it is empty, github in the bench job. Any other value fails the test.
func (b Budget) Limit(t testing.TB) time.Duration {
	t.Helper()
	limit, err := b.limit(os.Getenv("HOT_RUNNER"))
	if err != nil {
		t.Fatal(err)
	}
	return limit
}

func (b Budget) limit(runner string) (time.Duration, error) {
	switch runner {
	case "":
		return b.own, nil
	case "github":
		return b.github, nil
	}
	return 0, fmt.Errorf("HOT_RUNNER=%q is unknown: leave it empty or set github", runner)
}
