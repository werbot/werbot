package mysql

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	budgetNewText = 2 * time.Millisecond // spec 13 §4.1: a new text, added p99
	hotVariants   = 2000
	// ponytail: noise of shared CI runners; one attempt of three must pass.
	// Tighten to one when a dedicated runner measures the budgets.
	hotAttempts = 3
)

// variants returns n distinct texts: corpus lines, each with its own trailing comment.
func variants(tb testing.TB, n int) []string {
	rows := loadCorpus(tb)
	out := make([]string, n)
	for i := range out {
		out[i] = rows[i%len(rows)].sql + "\n-- " + strconv.Itoa(i)
	}
	return out
}

// latencies classifies each text once and returns the sorted durations.
func latencies(texts []string) []time.Duration {
	d := make([]time.Duration, len(texts))
	for i, sql := range texts {
		start := time.Now()
		classify(sql)
		d[i] = time.Since(start)
	}
	slices.Sort(d)
	return d
}

func pct(d []time.Duration, p int) time.Duration { return d[(len(d)-1)*p/100] }

// BenchmarkClassifyMySQL measures new texts (the parser has no cache); it
// reports only, TestHotPathClassifyMySQL holds the budget. The corpus case
// cycles through the corpus variants and reports p50 and p99.
func BenchmarkClassifyMySQL(b *testing.B) {
	var wide strings.Builder
	wide.WriteString("SELECT t0.a FROM t0")
	for i := 1; i <= 20; i++ {
		n := "t" + strconv.Itoa(i)
		wide.WriteString(" JOIN " + n + " ON " + n + ".id = t0.id")
	}
	for _, c := range []struct{ name, sql string }{
		{"select1", "SELECT 1"},
		{"typical", "SELECT o.id, o.total, c.name FROM orders o JOIN customers c ON c.id = o.customer_id " +
			"WHERE o.created_at >= '2026-01-01' AND c.country = 'DE' AND o.status IN ('paid', 'shipped') " +
			"ORDER BY o.created_at DESC LIMIT 50"},
		{"wide", wide.String()},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				classify(c.sql)
			}
		})
	}
	b.Run("corpus", func(b *testing.B) {
		texts := variants(b, hotVariants)
		var d []time.Duration
		for i := 0; b.Loop(); i++ {
			start := time.Now()
			classify(texts[i%len(texts)])
			d = append(d, time.Since(start))
		}
		slices.Sort(d)
		b.ReportMetric(float64(pct(d, 50).Nanoseconds())/1e3, "p50-us")
		b.ReportMetric(float64(pct(d, 99).Nanoseconds())/1e3, "p99-us")
	})
}

// TestHotPathClassifyMySQL holds the new-text budget: the p99 of classifying
// hotVariants corpus variants is at most budgetNewText in one of hotAttempts
// attempts. It runs only with HOT_BUDGET=1 (make bench-hot) and alone.
func TestHotPathClassifyMySQL(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	texts := variants(t, hotVariants)
	var results []string
	for range hotAttempts {
		d := latencies(texts)
		result := "new text p50 " + pct(d, 50).String() + " p99 " + pct(d, 99).String() + " (budget p99 " + budgetNewText.String() + ")"
		t.Log(result)
		if pct(d, 99) <= budgetNewText {
			return
		}
		results = append(results, result)
	}
	t.Fatalf("no attempt met the budget: %v", results)
}
