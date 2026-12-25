package sitequery_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Budgets of one classification (spec 16 §17).
const (
	budgetNs     = 2000
	budgetAllocs = 1
	hotAttempts  = 3 // noise of shared CI runners
)

var benchTexts = []string{
	"GET /v2/droplets?page=2&per_page=50",
	"GET /v2/droplets/123456",
	"GET /v2/kubernetes/clusters/c1/kubeconfig",
	"POST /v2/droplets/1/actions body:type=reboot",
	"POST /v2/droplets",
	"PUT /v2/firewalls/bb4b2611-3d72-467b-8602-280330ecd65c",
	"DELETE /v2/droplets/1",
	"DELETE /v2/apps/4f6c71e2-1e90-4762-9fee-6cc4a0a9f2cf",
}

func BenchmarkSiteClassify(b *testing.B) {
	c, ok := sitequery.ForPreset("digitalocean")
	if !ok {
		b.Fatal("no digitalocean preset")
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		c.Classify(benchTexts[i%len(benchTexts)], sqlclass.Options{})
		i++
	}
}

// TestHotPathSiteClassify holds BenchmarkSiteClassify at its budgets. It
// runs only with HOT_BUDGET=1 (make bench-hot) and alone.
func TestHotPathSiteClassify(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	var results []string
	for range hotAttempts {
		r := testing.Benchmark(BenchmarkSiteClassify)
		ns, allocs := r.NsPerOp(), r.AllocsPerOp()
		result := fmt.Sprintf("%d ns/op, %d allocs/op (budget %d ns, %d alloc)", ns, allocs, budgetNs, budgetAllocs)
		t.Log(result)
		if ns > 0 && ns <= budgetNs && allocs <= budgetAllocs {
			return
		}
		results = append(results, result)
	}
	t.Fatalf("no attempt met the budget: %v", results)
}
