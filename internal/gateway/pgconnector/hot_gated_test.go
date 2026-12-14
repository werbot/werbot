package pgconnector

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// budgetGated: a gated session's p50 may exceed an ungated one's by 2%.
const budgetGated = 1.02

// gatedProxy serves sessions the way a gate that held them and then started
// them leaves them: restricted (RestrictAll, so NoBulkCopy) and GateHeld.
func gatedProxy(tb testing.TB, cfg *postgresv1.Config, secret gateway.Secret) *proxy {
	return serveProxy(tb.Context(), tb, testResource(tb, cfg), secret, func(p *proxy) {
		p.prepare = func(ctx context.Context, s *gateway.Session) error {
			s.Restrictions = gateway.RestrictAll
			return Connector{}.GateWait(ctx, s, waitText)
		}
	})
}

// gatedConns are a direct, an ungated and a gated session with "bench" prepared.
func gatedConns(tb testing.TB) [3]*pgconn.PgConn {
	cfg, secret := realPG(tb)
	ungated := pair(tb, cfg, secret, serveProxy(tb.Context(), tb, testResource(tb, cfg), secret))
	return [3]*pgconn.PgConn{ungated[0], ungated[1], pair(tb, cfg, secret, gatedProxy(tb, cfg, secret))[1]}
}

// gatedOrders are the orders of the rounds of gatedSamples, in turn: the
// direct session first, then the ungated and the gated one, which swap
// places. A session that always ran right after a proxied one would read a
// host-dependent 1–5% slower or faster, as much as budgetGated.
var gatedOrders = [2][3]int{{0, 1, 2}, {0, 2, 1}}

// gatedSamples times n rounds of op on each of conns, interleaved.
func gatedSamples(tb testing.TB, conns [3]*pgconn.PgConn, op func(*pgconn.PgConn) error, n int) [3][]time.Duration {
	var ds [3][]time.Duration
	for r := range n {
		for _, i := range gatedOrders[r%len(gatedOrders)] {
			ds[i] = append(ds[i], timed(tb, conns[i], op))
		}
	}
	return ds
}

// TestGatedSamplesOrder checks that the ungated and the gated session swap
// places every round, after the direct one: each follows the other as often
// as it follows the direct session.
func TestGatedSamplesOrder(t *testing.T) {
	conns := [3]*pgconn.PgConn{new(pgconn.PgConn), new(pgconn.PgConn), new(pgconn.PgConn)}
	var got []int
	op := func(c *pgconn.PgConn) error {
		got = append(got, slices.Index(conns[:], c))
		return nil
	}
	ds := gatedSamples(t, conns, op, 4)
	if want := []int{0, 1, 2, 0, 2, 1, 0, 1, 2, 0, 2, 1}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	for i, d := range ds {
		if len(d) != 4 {
			t.Fatalf("session %d: %d samples, want 4", i, len(d))
		}
	}
}

// BenchmarkPostgresPassthroughGated reports what a gated session (NoBulkCopy,
// GateHeld) adds to a direct one and its p50 over an ungated one's. Budgets
// (gated by TestHotPathPostgresGated): added p50 ≤ 0.1 ms, p99 ≤ 0.5 ms,
// gated p50 ≤ ungated p50 × 1.02.
func BenchmarkPostgresPassthroughGated(b *testing.B) {
	conns := gatedConns(b)
	for name, op := range map[string]func(*pgconn.PgConn) error{"simple": simpleOp(b.Context()), "prepared": preparedOp(b.Context())} {
		b.Run(name, func(b *testing.B) {
			var ds [3][]time.Duration
			for b.Loop() {
				s := gatedSamples(b, conns, op, len(gatedOrders))
				for i := range ds {
					ds[i] = append(ds[i], s[i]...)
				}
			}
			d, u, g := hotpath.Pct(ds[0], 50), hotpath.Pct(ds[1], 50), hotpath.Pct(ds[2], 50)
			b.ReportMetric(float64((g-d).Microseconds())/1000, "added-p50-ms")
			b.ReportMetric(float64((hotpath.Pct(ds[2], 99)-hotpath.Pct(ds[0], 99)).Microseconds())/1000, "added-p99-ms")
			b.ReportMetric(g.Seconds()/u.Seconds(), "gated/ungated-p50")
		})
	}
}

// TestHotPathPostgresGated checks the budgets of a gated session against a
// direct and an ungated one, interleaved. It runs only with HOT_BUDGET=1
// (make bench-hot) and alone.
func TestHotPathPostgresGated(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	conns := gatedConns(t)
	t.Run("simple", func(t *testing.T) { gatedBudget(t, conns, simpleOp(t.Context())) })
	t.Run("prepared", func(t *testing.T) { gatedBudget(t, conns, preparedOp(t.Context())) })
}

// gatedBudget checks op over hotSamples interleaved runs, after hotWarmup.
func gatedBudget(t *testing.T, conns [3]*pgconn.PgConn, op func(*pgconn.PgConn) error) {
	t.Helper()
	hotpath.BestOf(t, func() (bool, string) {
		gatedSamples(t, conns, op, hotWarmup)
		ds := gatedSamples(t, conns, op, hotSamples)
		d, u, g := hotpath.Pct(ds[0], 50), hotpath.Pct(ds[1], 50), hotpath.Pct(ds[2], 50)
		p50, p99 := g-d, hotpath.Pct(ds[2], 99)-hotpath.Pct(ds[0], 99)
		ratio := g.Seconds() / u.Seconds()
		return p50 <= budgetP50 && p99 <= budgetP99 && ratio <= budgetGated,
			fmt.Sprintf("added p50 %v p99 %v (budget %v, %v); gated/ungated p50 %.3f (budget %.2f; direct p50 %v)",
				p50, p99, budgetP50, budgetP99, ratio, budgetGated, d)
	})
}
