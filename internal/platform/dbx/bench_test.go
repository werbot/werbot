package dbx_test

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/hotbudget"
)

// pairs times n alternating empty transactions: a plain pgx.BeginFunc and an
// InOrg (role and context in the same BEGIN round trip).
func pairs(tb testing.TB, pool *pgxpool.Pool, n int) (plain, inOrg []time.Duration) {
	tb.Helper()
	ctx, org, user := context.Background(), uuid.New(), uuid.New()
	empty := func(pgx.Tx) error { return nil }
	plain, inOrg = make([]time.Duration, n), make([]time.Duration, n)
	for i := range n {
		start := time.Now()
		if err := pgx.BeginFunc(ctx, pool, empty); err != nil {
			tb.Fatal(err)
		}
		plain[i] = time.Since(start)
		start = time.Now()
		if err := dbx.InOrg(ctx, pool, org, user, empty); err != nil {
			tb.Fatal(err)
		}
		inOrg[i] = time.Since(start)
	}
	return plain, inOrg
}

// pct is the p-th percentile of d; it sorts d.
func pct(d []time.Duration, p int) time.Duration {
	slices.Sort(d)
	return d[(len(d)-1)*p/100]
}

func micros(d time.Duration) float64 { return float64(d) / float64(time.Microsecond) }

// BenchmarkInOrgOverhead reports p50 and p99 of an empty pgx.BeginFunc and an
// empty InOrg, and the p99 difference, in µs.
func BenchmarkInOrgOverhead(b *testing.B) {
	pool, _ := dbtest.New(b)
	var plain, inOrg []time.Duration
	for b.Loop() {
		p, o := pairs(b, pool, 1)
		plain, inOrg = append(plain, p...), append(inOrg, o...)
	}
	b.ReportMetric(micros(pct(plain, 50)), "begin-p50-µs")
	b.ReportMetric(micros(pct(plain, 99)), "begin-p99-µs")
	b.ReportMetric(micros(pct(inOrg, 50)), "inorg-p50-µs")
	b.ReportMetric(micros(pct(inOrg, 99)), "inorg-p99-µs")
	b.ReportMetric(micros(pct(inOrg, 99)-pct(plain, 99)), "p99-diff-µs")
}

// TestHotPathInOrg holds p99(InOrg) − p99(pgx.BeginFunc) to hotbudget.InOrg over
// 5 000 pairs, best of 3; it runs only with HOT_BUDGET=1 and alone (make
// bench-hot).
func TestHotPathInOrg(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	budget := hotbudget.InOrg.Limit(t)
	pool, _ := dbtest.New(t)
	pairs(t, pool, 100) // warm the pool and the server
	var results []time.Duration
	for range 3 {
		plain, inOrg := pairs(t, pool, 5000)
		diff := pct(inOrg, 99) - pct(plain, 99)
		t.Logf("p99 begin %v, InOrg %v, diff %v (budget %v)", pct(plain, 99), pct(inOrg, 99), diff, budget)
		if diff <= budget {
			return
		}
		results = append(results, diff)
	}
	t.Errorf("over the budget of %v in 3 attempts: %v", budget, results)
}
