//go:build load

package load

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// L6 budgets (13 §4.1, §14): what Werbot may add to a direct connection on
// the same stand. Hard: a miss goes to the owner stage with a profile.
const (
	repeatP50   = 100 * time.Microsecond // repeated text or prepared statement, added p50
	repeatP99   = 500 * time.Microsecond // repeated text or prepared statement, added p99
	newTextP99  = 2 * time.Millisecond   // a text never sent before (full parse), added p99
	streamShare = 0.9                    // stream: gateway bytes/s ≥ 0.9 × the reference (direct, or a tcp resource: l6DB.tcpHost)
	connectP99  = 30 * time.Millisecond  // connect, added p99 over the database handshake
	vaultP99    = 20 * time.Millisecond  // precondition: OpenBao answers a kv get within it (p99)
	remoteP99   = 10 * time.Millisecond  // remote MCP tool repeated in one run, added p99 over execution
	exportRate  = 2000                   // audit events a second per sink
	// parserAllowance is the gateway RSS the WASM SQL parser may add to
	// gatewayBudget: its 700 MiB ceiling (13 §4.1 item 8, docs/scaling.md;
	// preflight 26: C28).
	parserAllowance = 734_003_200
)

// L6 method, as make bench-hot: direct and Werbot operations interleaved,
// each attempt after a warm-up, best of hotpath.Attempts (three).
const (
	l6Warmup        = 200
	l6Connects      = 200                   // connects per attempt (connect rows)
	l6StreamSamples = 5                     // stream reads each way per attempt, after one warm-up
	l6OpsEvery      = 50 * time.Millisecond // background: 20 operations a second per session
)

// TestL6 is the phase-3 load (13 §14): the database hot-path budgets of
// §4.1 through the gateway's SSH entry against a direct connection, the
// Vault connect, the warm remote db_query through nginx with affinity and
// the audit export rate, on the stand with the phase-3 targets.
// Each subtest sets up what it needs (SetupPhase3 runs once per process),
// so any one runs alone and in any order.
func TestL6(t *testing.T) {
	needStand(t)
	t.Run("DatabaseOverhead", l6DatabaseOverhead)
	t.Run("VaultConnect", l6VaultConnect)
	t.Run("RemoteDBQueryWarm", l6RemoteDBQueryWarm)
	t.Run("ExportThroughput", l6ExportThroughput)
}

// gwL6Budget is the gateway RSS budget of L6: gatewayBudget plus the parser.
func gwL6Budget(active int64) int64 { return gatewayBudget(active) + parserAllowance }

// added is the result of one attempt: Werbot's p50 and p99 minus direct's,
// and direct's p99 for reference.
type added struct{ p50, p99, d99 time.Duration }

// overhead interleaves direct and proxied: l6Warmup of each, then n of each,
// and returns the added p50 and p99 (nearest rank) of the first of
// hotpath.Attempts attempts within max50 (0: no p50 budget) and max99, else
// of the attempt with the lowest added p99, and that attempt's number.
func overhead(t testing.TB, direct, proxied func() time.Duration, n int, max50, max99 time.Duration) (added50, added99 time.Duration, attempt int) {
	t.Helper()
	a, k := bestOf(func() added {
		d, v := interleave(direct, proxied, l6Warmup, n)
		a := added{p50: p50(v) - p50(d), p99: p99(v) - p99(d), d99: p99(d)}
		t.Logf("added p50 %v, p99 %v (direct p99 %v)", a.p50, a.p99, a.d99)
		return a
	}, func(a added) bool { return (max50 == 0 || a.p50 <= max50) && a.p99 <= max99 },
		func(a added) float64 { return float64(a.p99) })
	return a.p50, a.p99, k
}

// interleave runs warm pairs of direct and proxied, then returns the
// times of n measured pairs.
func interleave(direct, proxied func() time.Duration, warm, n int) (d, v []time.Duration) {
	for range warm {
		direct()
		proxied()
	}
	d, v = make([]time.Duration, 0, n), make([]time.Duration, 0, n)
	for range n {
		d = append(d, direct())
		v = append(v, proxied())
	}
	return d, v
}

// throughput reads the stream of each op (direct, the optional relay, then
// Werbot; all read the same bytes) l6StreamSamples times, interleaved, after
// one warm-up each. It returns the median durations of the first of
// hotpath.Attempts attempts where Werbot reaches streamShare of the
// reference, the op before it, else of the attempt closest to it, and that
// attempt's number.
func throughput(t testing.TB, ops ...func() time.Duration) (medians []time.Duration, attempt int) {
	t.Helper()
	return bestOf(func() []time.Duration {
		ds := make([][]time.Duration, len(ops))
		for i := range l6StreamSamples + 1 {
			for j, op := range ops {
				if d := op(); i > 0 { // the first is the warm-up
					ds[j] = append(ds[j], d)
				}
			}
		}
		med := make([]time.Duration, len(ops))
		for j := range ds {
			med[j] = p50(ds[j])
		}
		t.Logf("stream medians %v (Werbot %.1f %% of the reference)", med, 100*refShare(med))
		return med
	}, func(med []time.Duration) bool { return refShare(med) >= streamShare },
		func(med []time.Duration) float64 { return -refShare(med) })
}

// refShare is Werbot's rate (the last median) over the reference's (the one
// before it) for the same bytes.
func refShare(med []time.Duration) float64 {
	return med[len(med)-2].Seconds() / med[len(med)-1].Seconds()
}

// bestOf makes up to hotpath.Attempts attempts and returns the first that
// passes, else the one with the lowest score, with its number (from 1).
func bestOf[R any](attempt func() R, pass func(R) bool, score func(R) float64) (R, int) {
	var best R
	k := 0
	for i := range hotpath.Attempts {
		r := attempt()
		if pass(r) {
			return r, i + 1
		}
		if i == 0 || score(r) < score(best) {
			best, k = r, i+1
		}
	}
	return best, k
}

// attemptOf names the attempt a result row comes from.
func attemptOf(k int) string { return fmt.Sprintf("attempt %d of %d", k, hotpath.Attempts) }

// timed times op, which must succeed: a failed operation fails the test
// (an error or a refusal is never a fast sample).
func timed(t testing.TB, name string, op func(context.Context) error) func() time.Duration {
	return func() time.Duration {
		t0 := time.Now()
		if err := op(t.Context()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return time.Since(t0)
	}
}

// ms formats d in milliseconds with microsecond precision.
func ms(d time.Duration) string { return fmt.Sprintf("%.3f ms", float64(d.Microseconds())/1000) }
