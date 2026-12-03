package metrics_test

import (
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/metrics"
)

func TestExposition(t *testing.T) {
	r := metrics.NewRegistry()
	c := r.Counter("werbot_test_total", "Test counter.", "reason", "busy")
	c.Inc()
	c.Add(2)
	assert.Same(t, c, r.Counter("werbot_test_total", "Test counter.", "reason", "busy"))
	r.Counter("werbot_test_total", "Test counter.", "reason", `a"b`).Inc()
	g := r.Gauge("werbot_test_active", "Test gauge.")
	g.Set(5)
	g.Add(-2)
	r.GaugeFunc("werbot_test_func", "Test func.", func() int64 { return 42 })
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	assert.Equal(t, 200, rec.Code)
	assert.Equal(t, "text/plain; version=0.0.4", rec.Header().Get("Content-Type"))
	assert.Equal(t, `# HELP werbot_test_active Test gauge.
# TYPE werbot_test_active gauge
werbot_test_active 3
# HELP werbot_test_func Test func.
# TYPE werbot_test_func gauge
werbot_test_func 42
# HELP werbot_test_total Test counter.
# TYPE werbot_test_total counter
werbot_test_total{reason="a\"b"} 1
werbot_test_total{reason="busy"} 3
`, rec.Body.String())
}

// TestGaugeVecFunc: the series of a GaugeVecFunc are what fn returns at
// each scrape: a value changes, a missing key leaves, nil exports none.
func TestGaugeVecFunc(t *testing.T) {
	r := metrics.NewRegistry()
	vals := map[string]int64{"b": 2, "a": 1}
	r.GaugeVecFunc("werbot_test_vec", "Test vec.", "sink", func() map[string]int64 { return vals })
	scrape := func() string {
		rec := httptest.NewRecorder()
		r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		return rec.Body.String()
	}
	assert.Equal(t, "# HELP werbot_test_vec Test vec.\n# TYPE werbot_test_vec gauge\nwerbot_test_vec{sink=\"a\"} 1\nwerbot_test_vec{sink=\"b\"} 2\n", scrape())
	vals = map[string]int64{"b": 7}
	assert.Equal(t, "# HELP werbot_test_vec Test vec.\n# TYPE werbot_test_vec gauge\nwerbot_test_vec{sink=\"b\"} 7\n", scrape())
	vals = nil
	assert.Equal(t, "# HELP werbot_test_vec Test vec.\n# TYPE werbot_test_vec gauge\n", scrape())
	assert.Panics(t, func() { r.GaugeVecFunc("werbot_test_vec", "x", "sink", func() map[string]int64 { return nil }) })
	assert.Panics(t, func() { r.Gauge("werbot_test_vec", "x") })
	assert.Panics(t, func() { r.GaugeVecFunc("werbot_test_nil", "x", "sink", nil) })
}

func TestRegistryPanics(t *testing.T) {
	r := metrics.NewRegistry()
	r.Counter("werbot_x_total", "x")
	assert.Panics(t, func() { r.Gauge("werbot_x_total", "x") })
	assert.Panics(t, func() { r.Counter("werbot_y_total", "y", "reason") })
	r.GaugeFunc("werbot_f", "f", func() int64 { return 0 })
	assert.Panics(t, func() { r.GaugeFunc("werbot_f", "f", func() int64 { return 0 }) })
	assert.Panics(t, func() { r.GaugeFunc("werbot_nil", "n", nil) })
}

func TestConcurrentUpdates(t *testing.T) {
	r := metrics.NewRegistry()
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			for range 1000 {
				r.Counter("werbot_c_total", "c").Inc()
				r.Gauge("werbot_g", "g").Add(1)
			}
		})
	}
	wg.Wait()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	assert.Contains(t, rec.Body.String(), "werbot_c_total 100000\n")
	assert.Contains(t, rec.Body.String(), "werbot_g 100000\n")
}

func TestPanickingGaugeFuncDoesNotWedgeRegistry(t *testing.T) {
	r := metrics.NewRegistry()
	r.GaugeFunc("werbot_bad", "bad", func() int64 { panic("boom") })
	assert.Panics(t, func() {
		r.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/metrics", nil))
	})
	done := make(chan struct{})
	go func() {
		r.Counter("werbot_after_total", "after").Inc()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("registry locked after panicking GaugeFunc")
	}
}
