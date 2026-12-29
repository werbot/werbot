//go:build load

package load

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/test/cluster"
)

// The measuring helpers of the load tests, exported for the load tests of
// other modules on this stand (EE L7): budgets, percentiles, result lines,
// the interleaved overhead method and the RSS of a stand service.

// l6Warmup is the warm-up of each side before an attempt of Overhead (make bench-hot).
const l6Warmup = 200

// GatewayBudget is the RSS budget of a gateway instance (10 §10.1) in decimal
// units: 2 500 sessions -> 840 000 000. It holds for every session kind but SSH (SSHBudget); a UDP
// session with 32 flows takes about 512 KiB (stage 6b), the L1 mix uses one flow per binding.
func GatewayBudget(active int64) int64 { return 200_000_000 + 256_000*active }

// SSHBudget is the RSS budget of a gateway instance with active SSH sessions,
// direct or relayed, in decimal units: 500 sessions -> 400 000 000. It covers
// what 500 of them with light traffic take; up to 166 sessions it is 200 MB.
func SSHBudget(active int64) int64 { return max(200_000_000, 100_000_000+600_000*active) }

// ServerBudget is the RSS budget of a server replica (10 §10.1); streams are
// the tunnel streams plus the relay streams (browsers and bridges).
func ServerBudget(streams int64) int64 { return 300_000_000 + 64_000*streams }

// RSS is the VmRSS of the main process of service's container, in bytes
// (Linux: /proc of the docker host).
func RSS(t testing.TB, st *cluster.Stand, service string) int64 {
	t.Helper()
	rss, err := ProcRSS(st.Container(t, service).PID)
	require.NoError(t, err)
	return rss
}

// ProcRSS is the VmRSS of pid, the main process of a container (docker inspect).
func ProcRSS(pid int) (int64, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("pid %d: not running", pid)
	}
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return parseVMRSS(f)
}

// parseVMRSS reads "VmRSS: <n> kB" of /proc/<pid>/status; procfs kB are 1024 bytes.
func parseVMRSS(r io.Reader) (int64, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")), 10, 64)
			return kb * 1024, err
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("no VmRSS")
}

// P99 is the nearest-rank 99th percentile: sorted[ceil(0.99*n) - 1]; 0 for no values.
func P99(d []time.Duration) time.Duration { return nearestRank(d, 99) }

// P50 is the nearest-rank median: sorted[ceil(0.5*n) - 1]; 0 for no values.
func P50(d []time.Duration) time.Duration { return nearestRank(d, 50) }

// nearestRank is the nearest-rank q-th percentile (0 < q ≤ 100) of d; d is not changed.
func nearestRank(d []time.Duration, q int) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := slices.Clone(d)
	slices.Sort(s)
	return s[(q*len(s)+99)/100-1]
}

// Report prints one result line for test/load/README.md and fails the test when pass is false.
func Report(t testing.TB, load, metric, criterion, result string, pass bool) {
	t.Helper()
	fmt.Println(resultLine(load, metric, criterion, result, pass))
	if !pass {
		t.Errorf("%s %s: %s, want %s", load, metric, result, criterion)
	}
}

func resultLine(load, metric, criterion, result string, pass bool) string {
	verdict := "PASS"
	if !pass {
		verdict = "FAIL"
	}
	return strings.Join([]string{"RESULT", load, metric, criterion, result, verdict}, " | ")
}

// added is the result of one attempt: Werbot's p50 and p99 minus direct's,
// and direct's p99 for reference.
type added struct{ p50, p99, d99 time.Duration }

// Overhead interleaves direct and proxied: l6Warmup of each, then n of each,
// and returns the added p50 and p99 (nearest rank) of the first of
// hotpath.Attempts attempts within max50 (0: no p50 budget) and max99, else
// of the attempt with the lowest added p99, and that attempt's number.
func Overhead(t testing.TB, direct, proxied func() time.Duration, n int, max50, max99 time.Duration) (added50, added99 time.Duration, attempt int) {
	t.Helper()
	a, k := bestOf(func() added {
		d, v := interleave(direct, proxied, l6Warmup, n)
		a := added{p50: P50(v) - P50(d), p99: P99(v) - P99(d), d99: P99(d)}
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
