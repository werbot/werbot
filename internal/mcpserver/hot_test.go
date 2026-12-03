package mcpserver

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// warmP99 is the p99 of n calls through a WarmPool whose session answers at once.
func warmP99(t *testing.T, w *WarmPool, run uuid.UUID, n int) time.Duration {
	t.Helper()
	lat := make([]time.Duration, n)
	for i := range lat {
		start := time.Now()
		if _, err := w.Query(t.Context(), run, warmType, warmQuery); err != nil {
			t.Fatal(err)
		}
		lat[i] = time.Since(start)
	}
	slices.Sort(lat)
	return lat[n*99/100]
}

// TestHotPathWarmPoolQuery holds the 10 µs budget of BenchmarkWarmPoolQuery,
// best of 3; it runs only with HOT_BUDGET=1 and alone.
func TestHotPathWarmPoolQuery(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	d := &warmDialer{}
	w := NewWarmPool(d.dial, WarmIdle)
	defer func() { _ = w.Close() }()
	run := uuid.New()
	var results []time.Duration
	for range 3 {
		p99 := warmP99(t, w, run, 10000)
		t.Logf("p99 %v", p99)
		if p99 <= 10*time.Microsecond {
			return
		}
		results = append(results, p99)
	}
	t.Errorf("over the 10 µs budget in 3 attempts: %v", results)
}
