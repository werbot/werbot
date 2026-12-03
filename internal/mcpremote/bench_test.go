package mcpremote

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// handlerP99 times tools/call run_status requests through the endpoint
// (guard, rate, envelope, go-sdk, BeforeCall, the recorded call) while next
// holds, with fakes that answer at once, and returns the p99.
func handlerP99(tb testing.TB, s *stand, next func() bool) time.Duration {
	c := newCall(1, "run_status", map[string]any{})
	var took []time.Duration
	for next() {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(c.body))
		for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
			"Authorization": "Bearer " + rawGood} {
			req.Header.Set(k, v)
		}
		for k, v := range c.header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		start := time.Now()
		s.ep.ServeHTTP(rec, req)
		took = append(took, time.Since(start))
		if rec.Code != http.StatusOK {
			tb.Fatalf("tools/call: %d %s", rec.Code, rec.Body)
		}
	}
	slices.Sort(took)
	return took[len(took)*99/100]
}

// BenchmarkMCPHandlerOverhead: a tools/call through the endpoint takes at
// most 1 ms at the p99 without SQL.
func BenchmarkMCPHandlerOverhead(b *testing.B) {
	s := newStand(b, nil)
	b.ReportAllocs()
	p99 := handlerP99(b, s, b.Loop)
	b.ReportMetric(float64(p99)/float64(time.Millisecond), "p99-ms")
	if p99 > time.Millisecond {
		b.Fatalf("p99 %v over 1 ms", p99)
	}
}

// TestHotPathMCPHandlerOverhead holds the 1 ms budget, best of 3; it runs
// only with HOT_BUDGET=1 and alone.
func TestHotPathMCPHandlerOverhead(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	s := newStand(t, nil)
	var results []time.Duration
	for range 3 {
		n := 0
		p99 := handlerP99(t, s, func() bool { n++; return n <= 2000 })
		t.Logf("p99 %v", p99)
		if p99 <= time.Millisecond {
			return
		}
		results = append(results, p99)
	}
	t.Errorf("over the 1 ms budget in 3 attempts: %v", results)
}
