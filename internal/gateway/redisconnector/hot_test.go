package redisconnector

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// Hot-path budgets (spec 13 §4.1): what the gateway may add to a direct
// session with the database.
const (
	budgetP50     = 100 * time.Microsecond // repeat, repeat-agent: added p50
	budgetP99     = 500 * time.Microsecond // repeat, repeat-agent, pipelined per command: added p99
	budgetNewP99  = 2 * time.Millisecond   // new text: added p99
	budgetStream  = 0.9                    // stream: gateway throughput ≥ 0.9 × direct
	budgetConnect = 30 * time.Millisecond  // connect: added p99

	hotWarmup   = 200
	hotSamples  = 5000
	hotBatches  = 500
	hotConnects = 200
	// An attempt compares the median of 5 interleaved stream reads each way.
	hotStreamSamples = 5
)

// TestHotPathRedis measures, against the fake database on loopback (Ruling
// G19), what the gateway adds to a direct session; the stream scenario
// runs against the stand's Redis (Ruling CB1, make e2e-databases). Each
// scenario interleaves direct and gateway operations and passes when one of
// hotpath.Attempts attempts meets its budget. It runs only with
// HOT_BUDGET=1 (make bench-hot) and alone: other tests would share its CPU.
func TestHotPathRedis(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	f := benchDB(t)
	human := startGW(t, f.addr, gwOpts{hooks: ruled(false)}).addr
	agent := startGW(t, f.addr, gwOpts{hooks: ruled(true), secret: agentPass}).addr
	t.Run("repeat", func(t *testing.T) {
		latencyBudget(t, cmdOps(benchPair(t, f, human, "app"), 1, repeat), hotSamples, 1, budgetP50, budgetP99)
	})
	t.Run("repeat-agent", func(t *testing.T) {
		latencyBudget(t, cmdOps(benchPair(t, f, agent, "agent"), 1, repeat), hotSamples, 1, budgetP50, budgetP99)
	})
	t.Run("new", func(t *testing.T) {
		latencyBudget(t, cmdOps(benchPair(t, f, human, "app"), 1, newCmd), hotSamples, 1, 0, budgetNewP99)
	})
	t.Run("pipelined", func(t *testing.T) {
		latencyBudget(t, cmdOps(benchPair(t, f, human, "app"), batch, pipelined), hotBatches, batch, 0, budgetP99)
	})
	t.Run("stream", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("the stream budget is measured on Linux only, as in stage 17: elsewhere a loopback relay is bound by syscalls")
		}
		addr := hotpath.Stand(t, "WERBOT_TEST_REDIS")
		gw := startGW(t, addr, gwOpts{secret: standPassword}).addr
		c := standPair(t, addr, gw)
		if c[0].do([]byte(enc("SET", "stream", strings.Repeat("s", streamBytes))), 1) != nil {
			t.Fatal("SET stream failed")
		}
		t.Cleanup(func() { _ = c[0].do([]byte(enc("DEL", "stream")), 1) })
		hotpath.BestOf(t, func() (bool, string) { return streamAttempt(t, cmdOps(standPair(t, addr, gw), 1, stream)) })
	})
	t.Run("connect", func(t *testing.T) {
		gw := startGW(t, f.addr, gwOpts{}).addr
		hotpath.BestOf(t, func() (bool, string) {
			var d, v []time.Duration
			for range hotConnects {
				d = append(d, connectTime(t, f.addr, "app"))
				v = append(v, connectTime(t, gw, ""))
			}
			added := hotpath.Pct(v, 99) - hotpath.Pct(d, 99)
			return added <= budgetConnect, fmt.Sprintf("added p99 %v (budget %v; direct p99 %v)", added, budgetConnect, hotpath.Pct(d, 99))
		})
	})
}

// latencyBudget checks the added p50 (unless p50Budget is 0) and p99 per
// command of o, a batch of n commands, over samples interleaved
// operations after hotWarmup of each.
func latencyBudget(t *testing.T, o opPair, samples, n int, p50Budget, p99Budget time.Duration) {
	t.Helper()
	hotpath.BestOf(t, func() (bool, string) {
		for range hotWarmup {
			timed(t, o[0])
			timed(t, o[1])
		}
		d, v := make([]time.Duration, 0, samples), make([]time.Duration, 0, samples)
		for range samples {
			d = append(d, timed(t, o[0]))
			v = append(v, timed(t, o[1]))
		}
		per := time.Duration(n)
		p50, p99 := (hotpath.Pct(v, 50)-hotpath.Pct(d, 50))/per, (hotpath.Pct(v, 99)-hotpath.Pct(d, 99))/per
		return (p50Budget == 0 || p50 <= p50Budget) && p99 <= p99Budget, fmt.Sprintf("added p50 %v p99 %v per command (budget %v, %v; direct p50 %v p99 %v)",
			p50, p99, p50Budget, p99Budget, hotpath.Pct(d, 50), hotpath.Pct(d, 99))
	})
}

// streamAttempt reads the stream value hotStreamSamples times each way,
// interleaved, after one warm-up each, and compares the median durations.
func streamAttempt(t *testing.T, o opPair) (bool, string) {
	timed(t, o[0])
	timed(t, o[1])
	var d, v []time.Duration
	for range hotStreamSamples {
		d = append(d, timed(t, o[0]))
		v = append(v, timed(t, o[1]))
	}
	md, mv := hotpath.Pct(d, 50), hotpath.Pct(v, 50)
	ratio := md.Seconds() / mv.Seconds()
	mb := float64(streamBytes) / 1e6
	return ratio >= budgetStream, fmt.Sprintf("ratio %.3f (budget %.2f; direct %.0f MB/s, gateway %.0f MB/s)",
		ratio, budgetStream, mb/md.Seconds(), mb/mv.Seconds())
}
