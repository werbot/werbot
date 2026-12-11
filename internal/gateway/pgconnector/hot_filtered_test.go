package pgconnector

import (
	"io"
	"os"
	"runtime"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// identityFilter is a session filter that changes nothing: what the
// connector's filter path costs on its own.
type identityFilter struct{}

func (identityFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }
func (identityFilter) Cell(_ string, v []byte) []byte  { return v }
func (identityFilter) JSON(v []byte) ([]byte, error)   { return v, nil }

// filteredPair is a direct connection to the test database and one through
// the connector under an identity filter.
func filteredPair(tb testing.TB, cfg *postgresv1.Config, secret gateway.Secret) [2]*pgconn.PgConn {
	tb.Helper()
	p := serveProxy(tb.Context(), tb, testResource(tb, cfg), secret, func(p *proxy) { p.hooks.Filter = gateway.NewFilter(identityFilter{}) })
	return pair(tb, cfg, secret, p)
}

// BenchmarkPostgresStreamFiltered reads streamRows rows of streamRowBytes
// directly and through the connector under an identity filter.
func BenchmarkPostgresStreamFiltered(b *testing.B) {
	cfg, secret := realPG(b)
	stream(b, filteredPair(b, cfg, secret), streamRows, streamRowBytes)
}

// TestHotPathPostgresFiltered holds TestHotPathBudget's simple, prepared
// and stream budgets for a session under an identity filter (Ruling C31):
// every row decoded, every cell passed through the filter. It runs only
// with HOT_BUDGET=1 and alone.
func TestHotPathPostgresFiltered(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	cfg, secret := realPG(t)
	conns := filteredPair(t, cfg, secret)
	t.Run("simple", func(t *testing.T) { latencyBudget(t, conns, simpleOp(t.Context())) })
	t.Run("prepared", func(t *testing.T) { latencyBudget(t, conns, preparedOp(t.Context())) })
	t.Run("stream", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("the stream budget is measured on Linux only (TestHotPathBudget)")
		}
		hotpath.BestOf(t, func() (bool, string) { return streamAttempt(t, filteredPair(t, cfg, secret)) })
	})
}
