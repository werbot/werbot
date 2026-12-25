package kubeproxy_test

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// Hot-path budget (Ruling R8): what the handler adds to a repeated GET of a list
// of 4 KiB over a kept-alive connection.
const (
	budgetP50 = 200 * time.Microsecond
	budgetP99 = time.Millisecond

	hotWarmup  = 200
	hotSamples = 3000
)

// listBench gets the list through the gateway and straight from the API server.
type listBench struct{ via, direct func() time.Duration }

func newListBench(tb testing.TB) *listBench {
	tb.Helper()
	e := newEnv(tb, kubetest.Options{})
	e.sink.drop = true
	roots := x509.NewCertPool()
	require.True(tb, roots.AppendCertsFromPEM([]byte(e.api.CA.PEM)))
	c := &http.Client{Transport: &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	tb.Cleanup(c.CloseIdleConnections)
	token := string(e.session.Secret.Values()[0])
	e.start(tb, nil)
	return &listBench{
		via:    func() time.Duration { return timedGet(tb, e.front.Client(), e.front.URL+podsPath, "") },
		direct: func() time.Duration { return timedGet(tb, c, e.api.URL.String()+podsPath, "Bearer "+token) },
	}
}

func timedGet(tb testing.TB, c *http.Client, url, authorization string) time.Duration {
	r, err := http.NewRequest(http.MethodGet, url, nil) //nolint:noctx // timed
	require.NoError(tb, err)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	start := time.Now()
	res, err := c.Do(r)
	if err != nil {
		tb.Fatal(err)
	}
	n, err := io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	d := time.Since(start)
	if err != nil || res.StatusCode != http.StatusOK || n != kubetest.ListSize {
		tb.Fatalf("get: %d, %d bytes, %v", res.StatusCode, n, err)
	}
	return d
}

// added interleaves n direct requests and n through the gateway and returns the
// p50 and p99 the gateway adds, and a line for the log.
func (b *listBench) added(n int) (p50, p99 time.Duration, line string) {
	d, v := make([]time.Duration, 0, n), make([]time.Duration, 0, n)
	for range n {
		d, v = append(d, b.direct()), append(v, b.via())
	}
	p50, p99 = hotpath.Pct(v, 50)-hotpath.Pct(d, 50), hotpath.Pct(v, 99)-hotpath.Pct(d, 99)
	return p50, p99, fmt.Sprintf("added p50 %v p99 %v (budget %v, %v; direct p50 %v p99 %v)",
		p50, p99, budgetP50, budgetP99, hotpath.Pct(d, 50), hotpath.Pct(d, 99))
}

// BenchmarkKubeProxyRequest reports the added p50 and p99;
// TestHotPathKubeProxyRequest holds the budget.
func BenchmarkKubeProxyRequest(b *testing.B) {
	lb := newListBench(b)
	lb.added(hotWarmup)
	b.ReportAllocs()
	b.ResetTimer()
	p50, p99, _ := lb.added(b.N)
	b.ReportMetric(float64(p50)/1e3, "added-p50-µs")
	b.ReportMetric(float64(p99)/1e3, "added-p99-µs")
}

// TestHotPathKubeProxyRequest runs only with HOT_BUDGET=1 (make bench-hot) and
// alone; one of hotpath.Attempts attempts must meet the budget.
func TestHotPathKubeProxyRequest(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	lb := newListBench(t)
	hotpath.BestOf(t, func() (bool, string) {
		lb.added(hotWarmup)
		p50, p99, line := lb.added(hotSamples)
		return p50 <= budgetP50 && p99 <= budgetP99, line
	})
}
