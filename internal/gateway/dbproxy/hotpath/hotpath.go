// Package hotpath holds the helpers of the hot-path budget tests
// (TestHotPath*, make bench-hot) of the database connectors. Only tests
// import it.
package hotpath

import (
	"os"
	"slices"
	"testing"
	"time"
)

// Attempts is how many attempts a budget gets; one must pass.
// ponytail: noise of shared CI runners. Tighten to one when a dedicated
// runner measures the budgets.
const Attempts = 3

// BestOf runs attempt up to Attempts times and stops at the first that
// meets its budget; it fails the test with the result of every attempt.
func BestOf(t testing.TB, attempt func() (ok bool, result string)) {
	t.Helper()
	var results []string
	for i := range Attempts {
		ok, result := attempt()
		t.Logf("attempt %d: %s", i+1, result)
		if ok {
			return
		}
		results = append(results, result)
	}
	t.Errorf("over budget in %d attempts: %v", Attempts, results)
}

// Pct is the q-th percentile of ds (0 ≤ q < 100); ds is not changed.
func Pct(ds []time.Duration, q int) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[(len(s)*q)/100]
}

// Stand is the address of the stand's database that env names (make
// e2e-databases); without it the test skips. A stream budget runs against
// the real database: a fake serving at memory speed would test the fake.
func Stand(t testing.TB, env string) string {
	t.Helper()
	addr := os.Getenv(env)
	if addr == "" {
		t.Skip("the stream budget runs against the stand database: " + env + " is not set (make e2e-databases)")
	}
	return addr
}
