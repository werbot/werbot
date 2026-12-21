package httpproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// Hot-path budget (C §1.7, Ruling C18): what the proxy adds to a repeated
// GET with a 1 KiB answer over a kept-alive connection.
const (
	budgetP50 = 200 * time.Microsecond
	budgetP99 = time.Millisecond

	hotWarmup  = 200
	hotSamples = 3000
)

// proxyBench is a client of an upstream through the proxy and a direct one.
type proxyBench struct {
	via, direct       *http.Client
	viaURL, directURL string
}

func newProxyBench(tb testing.TB) *proxyBench {
	tb.Helper()
	answer := strings.Repeat("x", 1024)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) }))
	tb.Cleanup(up.Close)
	s, _ := session(up)
	s.Recording = gateway.NopRecording(uuid.Nil, 0, 0, "")
	p, err := New(s, Config{Upstream: plainUpstream(), Guard: siteGuard(s, gateway.SessionHooks{PDP: &policy{}}, ""),
		Injection: InjectionFor(gateway.Secret{Kind: "basic", Value: []byte(`{"username":"user","password":"bench-credential"}`)})}) // masking is measured
	require.NoError(tb, err)
	front := httptest.NewServer(p)
	tb.Cleanup(func() { front.Close(); _ = p.Close() })
	client := func() *http.Client { return &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}} }
	b := &proxyBench{via: client(), direct: client(), viaURL: front.URL, directURL: up.URL}
	tb.Cleanup(func() { b.via.CloseIdleConnections(); b.direct.CloseIdleConnections() })
	return b
}

// get times one GET of url through c.
func (b *proxyBench) get(tb testing.TB, c *http.Client, url string) time.Duration {
	start := time.Now()
	res, err := c.Get(url)
	if err != nil {
		tb.Fatal(err)
	}
	n, err := io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	d := time.Since(start)
	if err != nil || res.StatusCode != http.StatusOK || n != 1024 {
		tb.Fatalf("get: %d, %d bytes, %v", res.StatusCode, n, err)
	}
	return d
}

// added interleaves n direct and proxied requests and returns the p50 and
// p99 the proxy adds, and a line for the log.
func (b *proxyBench) added(tb testing.TB, n int) (p50, p99 time.Duration, line string) {
	d, v := make([]time.Duration, 0, n), make([]time.Duration, 0, n)
	for range n {
		d = append(d, b.get(tb, b.direct, b.directURL))
		v = append(v, b.get(tb, b.via, b.viaURL))
	}
	p50, p99 = hotpath.Pct(v, 50)-hotpath.Pct(d, 50), hotpath.Pct(v, 99)-hotpath.Pct(d, 99)
	return p50, p99, fmt.Sprintf("added p50 %v p99 %v (budget %v, %v; direct p50 %v p99 %v)",
		p50, p99, budgetP50, budgetP99, hotpath.Pct(d, 50), hotpath.Pct(d, 99))
}

// BenchmarkHTTPProxyOverhead repeats a GET through the proxy and straight to
// the upstream, interleaved; it reports the added p50 and p99.
// TestHotPathHTTPProxyOverhead holds the budget.
func BenchmarkHTTPProxyOverhead(b *testing.B) {
	pb := newProxyBench(b)
	for range hotWarmup {
		pb.get(b, pb.via, pb.viaURL)
	}
	var d, v []time.Duration
	b.ReportAllocs()
	for b.Loop() {
		d = append(d, pb.get(b, pb.direct, pb.directURL))
		v = append(v, pb.get(b, pb.via, pb.viaURL))
	}
	b.ReportMetric(float64(hotpath.Pct(v, 50)-hotpath.Pct(d, 50))/1e3, "added-p50-µs")
	b.ReportMetric(float64(hotpath.Pct(v, 99)-hotpath.Pct(d, 99))/1e3, "added-p99-µs")
}

// TestHotPathHTTPProxyOverhead holds what the proxy adds at budgetP50 and
// budgetP99 over hotSamples interleaved requests, in one of hotpath.Attempts
// attempts. It runs only with HOT_BUDGET=1 (make bench-hot) and alone.
func TestHotPathHTTPProxyOverhead(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	pb := newProxyBench(t)
	hotpath.BestOf(t, func() (bool, string) {
		pb.added(t, hotWarmup)
		p50, p99, line := pb.added(t, hotSamples)
		return p50 <= budgetP50 && p99 <= budgetP99, line
	})
}
