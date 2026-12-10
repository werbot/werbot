package gateway

import (
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// budgetFilterNone is the hot-path budget of a session's filters when no
// filter is added (preflight 37, C31).
const budgetFilterNone = 20 * time.Nanosecond

// BenchmarkFilterNone: the check authorizeSession makes for the output
// filters of a session when no filter is added.
func BenchmarkFilterNone(b *testing.B) {
	p := newPipeline(&fakeControl{}, Config{Runtime: NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))}, slog.New(slog.DiscardHandler))
	b.Cleanup(p.stopNow)
	b.ReportAllocs()
	for b.Loop() {
		if p.cfg.Runtime.filters() != nil {
			b.Fatal("a filter is added")
		}
	}
}

// TestHotPathFilter holds the budget of the filters (None 20 ns/op, 0
// allocs/op), best of 3; it runs only with HOT_BUDGET=1 and alone (make
// bench-hot).
func TestHotPathFilter(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	hotpath.BestOf(t, func() (bool, string) {
		r := testing.Benchmark(BenchmarkFilterNone)
		per, allocs := time.Duration(r.NsPerOp()), r.AllocsPerOp()
		return per <= budgetFilterNone && allocs == 0, fmt.Sprintf("FilterNone %v/op, %d allocs/op", per, allocs)
	})
}
