package samlidp_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/samlidp"
)

// budgetP99 is the budget of one signed response (spec 16 §17).
const budgetP99 = 10 * time.Millisecond

func BenchmarkSAMLResponse(b *testing.B) {
	k, a := testKey(b), testAssertion()
	b.ReportAllocs()
	for b.Loop() {
		respond(b, k, a)
	}
}

// TestHotPathSAMLResponse holds one signed response at its budget. It runs
// only with HOT_BUDGET=1 (make bench-hot) and alone.
func TestHotPathSAMLResponse(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	k, a := testKey(t), testAssertion()
	hotpath.BestOf(t, func() (bool, string) {
		took := make([]time.Duration, 1000)
		for i := range took {
			start := time.Now()
			_, err := samlidp.Response(k, a)
			took[i] = time.Since(start)
			if err != nil {
				t.Fatal(err)
			}
		}
		p50, p99 := hotpath.Pct(took, 50), hotpath.Pct(took, 99)
		return p99 <= budgetP99, fmt.Sprintf("p50 %v, p99 %v (budget %v)", p50, p99, budgetP99)
	})
}
