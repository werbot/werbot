package vault

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// budgetFetchCachedToken is what one fetch with a warm token may add (spec 13
// §4.1: no Vault login per session, one request per fetch).
const budgetFetchCachedToken = time.Millisecond

// BenchmarkVaultFetchCachedToken times Fetch with a warm token against an
// in-memory KV v2, so it measures Werbot's share without Vault's answer
// time; logins/op must stay 0 and requests/op 1 (the read: the mount is
// confirmed once, Ruling T6-c).
func BenchmarkVaultFetchCachedToken(b *testing.B) {
	f := newFake()
	p, _ := memProvider(f)
	auth, st := &fakeAuth{material: material}, jwtStore()
	if _, err := p.Fetch(b.Context(), st, refMain, auth); err != nil {
		b.Fatal(err)
	}
	before, sent := f.logins(), f.total()
	b.ResetTimer()
	for b.Loop() {
		if _, err := p.Fetch(b.Context(), st, refMain, auth); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(f.logins()-before)/float64(b.N), "logins/op")
	b.ReportMetric(float64(f.total()-sent)/float64(b.N), "requests/op")
}

// TestHotPathVaultFetchCachedToken holds the 1 ms budget of a fetch with a
// warm token, 0 logins and 1 request per fetch, best of 3; it runs only with
// HOT_BUDGET=1 and alone (make bench-hot).
func TestHotPathVaultFetchCachedToken(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	hotpath.BestOf(t, func() (bool, string) {
		r := testing.Benchmark(BenchmarkVaultFetchCachedToken)
		per, logins, reqs := time.Duration(r.NsPerOp()), r.Extra["logins/op"], r.Extra["requests/op"]
		return per <= budgetFetchCachedToken && logins == 0 && reqs == 1,
			fmt.Sprintf("Fetch %v/op, %v logins/op, %v requests/op", per, logins, reqs)
	})
}
