package gateway

import (
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// budgetSnapshotPart is the hot-path budget of Runtime.SnapshotPart.
const budgetSnapshotPart = 20 * time.Nanosecond

// BenchmarkSnapshotPart: the part lookup a module makes per session.
func BenchmarkSnapshotPart(b *testing.B) {
	rt := NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	rt.applyParts(&gatewayv1.Snapshot{ModuleParts: map[string][]byte{"dyncreds": []byte("part"), "rotation": []byte("part")}})
	b.ReportAllocs()
	for b.Loop() {
		if rt.SnapshotPart("dyncreds") == nil {
			b.Fatal("no part")
		}
	}
}

// TestHotPathSnapshotPart holds the 20 ns/op and 0 allocs/op budget, best
// of 3; it runs only with HOT_BUDGET=1 and alone (make bench-hot).
func TestHotPathSnapshotPart(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	hotpath.BestOf(t, func() (bool, string) {
		r := testing.Benchmark(BenchmarkSnapshotPart)
		per, allocs := time.Duration(r.NsPerOp()), r.AllocsPerOp()
		return per <= budgetSnapshotPart && allocs == 0, fmt.Sprintf("SnapshotPart %v/op, %d allocs/op", per, allocs)
	})
}
