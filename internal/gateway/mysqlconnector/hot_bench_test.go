package mysqlconnector

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"

	"github.com/werbot/werbot/internal/gateway"
)

// Hot-path budgets (spec 13 §4.1): what the gateway may add to a direct
// session with the database.
const (
	budgetP50     = 100 * time.Microsecond // repeat, repeat-agent, prepared: added p50
	budgetP99     = 500 * time.Microsecond // repeat, repeat-agent, prepared: added p99
	budgetNewP99  = 2 * time.Millisecond   // new text: added p99
	budgetStream  = 0.9                    // stream: gateway throughput ≥ 0.9 × direct
	budgetConnect = 30 * time.Millisecond  // connect: added p99

	hotWarmup   = 200
	hotSamples  = 5000
	hotConnects = 200
	// ponytail: noise of shared CI runners; one attempt of three must pass.
	// Tighten to one when a dedicated runner measures the budgets.
	hotAttempts = 3
	// An attempt compares the median of 5 interleaved stream reads each way.
	hotStreamSamples = 5
)

// TestHotPathMySQL measures, against the fake database on loopback (Ruling
// G19), what the gateway adds to a direct session: each scenario interleaves
// direct and gateway operations and passes when one of hotAttempts attempts
// meets its budget. It runs only with HOT_BUDGET=1 (make bench-hot) and
// alone: other tests would share its CPU.
func TestHotPathMySQL(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	db := benchDB(t, 1, 1)
	human, agent := benchGateway(t, db, ruled(false)), benchGateway(t, db, ruled(true))
	t.Run("repeat", func(t *testing.T) {
		latencyBudget(t, textOps(benchPair(t, db.Addr, human), repeatText), budgetP50, budgetP99)
	})
	t.Run("repeat-agent", func(t *testing.T) {
		latencyBudget(t, textOps(benchPair(t, db.Addr, agent), repeatText), budgetP50, budgetP99)
	})
	t.Run("prepared", func(t *testing.T) {
		latencyBudget(t, preparedOps(t, benchPair(t, db.Addr, human)), budgetP50, budgetP99)
	})
	t.Run("new", func(t *testing.T) {
		latencyBudget(t, textOps(benchPair(t, db.Addr, human), newText), 0, budgetNewP99)
	})
	t.Run("stream", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("the stream budget is measured on Linux only, as in stage 17: elsewhere a loopback relay is bound by syscalls")
		}
		sdb := benchDB(t, streamRows, streamRowBytes)
		gw := benchGateway(t, sdb, gateway.SessionHooks{})
		bestOf(t, func() (bool, string) { return streamAttempt(t, benchPair(t, sdb.Addr, gw)) }) // new connections each attempt
	})
	t.Run("connect", func(t *testing.T) {
		gw := benchGateway(t, db, gateway.SessionHooks{})
		connectTime(t, gw, true) // the gateway's server (RSA key) on first use
		bestOf(t, func() (bool, string) {
			var d, v []time.Duration
			for range hotConnects {
				d = append(d, connectTime(t, db.Addr, false))
				v = append(v, connectTime(t, gw, true))
			}
			added := pct(v, 99) - pct(d, 99)
			return added <= budgetConnect, fmt.Sprintf("added p99 %v (budget %v; direct p99 %v)", added, budgetConnect, pct(d, 99))
		})
	})
}

// bestOf runs attempt up to hotAttempts times and stops at the first that
// meets its budget; it fails the test with the result of every attempt.
// ponytail: copy of pgconnector's bestOf (Ruling G19); extract a shared
// test helper when stage 20 needs a third copy.
func bestOf(t *testing.T, attempt func() (ok bool, result string)) {
	t.Helper()
	var results []string
	for i := range hotAttempts {
		ok, result := attempt()
		t.Logf("attempt %d: %s", i+1, result)
		if ok {
			return
		}
		results = append(results, result)
	}
	t.Errorf("over budget in %d attempts: %v", hotAttempts, results)
}

// latencyBudget checks the added p50 (unless p50Budget is 0) and p99 of o
// over hotSamples interleaved operations, after hotWarmup of each.
func latencyBudget(t *testing.T, o opPair, p50Budget, p99Budget time.Duration) {
	t.Helper()
	bestOf(t, func() (bool, string) {
		for range hotWarmup {
			timed(t, o[0])
			timed(t, o[1])
		}
		d, v := make([]time.Duration, 0, hotSamples), make([]time.Duration, 0, hotSamples)
		for range hotSamples {
			d = append(d, timed(t, o[0]))
			v = append(v, timed(t, o[1]))
		}
		p50, p99 := pct(v, 50)-pct(d, 50), pct(v, 99)-pct(d, 99)
		return (p50Budget == 0 || p50 <= p50Budget) && p99 <= p99Budget, fmt.Sprintf("added p50 %v p99 %v (budget %v, %v; direct p50 %v p99 %v)",
			p50, p99, p50Budget, p99Budget, pct(d, 50), pct(d, 99))
	})
}

// streamAttempt reads hotStreamSamples results each way, interleaved, after
// one warm-up each, and compares the median durations.
func streamAttempt(t *testing.T, conns [2]*client.Conn) (bool, string) {
	o := streamOps(conns)
	timed(t, o[0])
	timed(t, o[1])
	var d, v []time.Duration
	for range hotStreamSamples {
		d = append(d, timed(t, o[0]))
		v = append(v, timed(t, o[1]))
	}
	md, mv := pct(d, 50), pct(v, 50)
	ratio := md.Seconds() / mv.Seconds()
	mb := float64(streamRows*streamRowBytes) / 1e6
	return ratio >= budgetStream, fmt.Sprintf("ratio %.3f (budget %.2f; direct %.0f MB/s, gateway %.0f MB/s)",
		ratio, budgetStream, mb/md.Seconds(), mb/mv.Seconds())
}
