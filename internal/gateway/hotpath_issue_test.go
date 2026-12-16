package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/platform/metrics"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// Hot-path budgets of Pipeline.issue (preflight 35, G2).
const (
	budgetIssueNone = 20 * time.Nanosecond
	budgetIssueSkip = 50 * time.Nanosecond
)

// benchIssue measures issue for a session of a "postgres" resource on a
// pipeline with issuers.
func benchIssue(b *testing.B, issuers ...Issuer) {
	p := newPipeline(&fakeControl{}, Config{Runtime: NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))}, slog.New(slog.DiscardHandler))
	b.Cleanup(p.stopNow)
	for _, i := range issuers {
		p.cfg.Runtime.AddIssuer(i)
	}
	s := &Session{ID: uuid.New(), Resource: Resource{ID: uuid.New(), Name: "db", Type: "postgres", Config: []byte(`{}`)},
		Secret: Secret{Kind: "password", Value: []byte("pw")}}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if err := p.issue(ctx, s); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkIssueNone: a session without any issuer.
func BenchmarkIssueNone(b *testing.B) { benchIssue(b) }

// BenchmarkIssueSkip: a session with one issuer of another type.
func BenchmarkIssueSkip(b *testing.B) {
	benchIssue(b, Issuer{Feature: "dynamic_db_users", Types: []string{"mysql"}, Applies: func(sdkgw.Resource) bool { return true },
		Issue: func(context.Context, sdkgw.Session, sdkgw.Secret) (sdkgw.Secret, func(context.Context) error, error) {
			panic("not this type")
		}})
}

// TestHotPathIssue holds the budgets of issue (None 20 ns/op, Skip 50
// ns/op, both 0 allocs/op), best of 3; it runs only with HOT_BUDGET=1 and
// alone (make bench-hot).
func TestHotPathIssue(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	for name, c := range map[string]struct {
		bench  func(*testing.B)
		budget time.Duration
	}{"None": {BenchmarkIssueNone, budgetIssueNone}, "Skip": {BenchmarkIssueSkip, budgetIssueSkip}} {
		hotpath.BestOf(t, func() (bool, string) {
			r := testing.Benchmark(c.bench)
			per, allocs := time.Duration(r.NsPerOp()), r.AllocsPerOp()
			return per <= c.budget && allocs == 0, fmt.Sprintf("Issue%s %v/op, %d allocs/op", name, per, allocs)
		})
	}
}
