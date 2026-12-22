package orgkey_test

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// BenchmarkKeysOpenCached opens a secret of 32 bytes with a cached key; the
// budget is that of TestHotPathKeysOpenCached.
func BenchmarkKeysOpenCached(b *testing.B) {
	r := newRig(b)
	k := r.replica(b, r.box)
	v := seal(b, k, r.a, "0123456789abcdef0123456789abcdef")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := k.Open(b.Context(), r.a, v.ct, v.keyID); err != nil {
			b.Fatal(err)
		}
	}
}

// TestHotPathKeysOpenCached holds the budget of 5 µs per value opened with a
// cached key, best of 3; it runs only with HOT_BUDGET=1 and alone (make bench-hot).
func TestHotPathKeysOpenCached(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	const budget = 5 * time.Microsecond
	var results []time.Duration
	for range 3 {
		res := testing.Benchmark(BenchmarkKeysOpenCached)
		require.Positive(t, res.N)
		perOp := time.Duration(res.NsPerOp())
		t.Logf("open with a cached key: %v (%d runs)", perOp, res.N)
		if perOp <= budget {
			return
		}
		results = append(results, perOp)
	}
	t.Errorf("over the %v budget in 3 attempts: %v", budget, results)
}
