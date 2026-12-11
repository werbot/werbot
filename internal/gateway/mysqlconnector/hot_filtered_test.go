package mysqlconnector

import (
	"io"
	"os"
	"runtime"
	"testing"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// identityFilter is a session filter that changes nothing: what the
// connector's filter path costs on its own.
type identityFilter struct{}

func (identityFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }
func (identityFilter) Cell(_ string, v []byte) []byte  { return v }
func (identityFilter) JSON(v []byte) ([]byte, error)   { return v, nil }

// identityFiltered are hooks h with an identity filter.
func identityFiltered(h gateway.SessionHooks) gateway.SessionHooks {
	h.Filter = gateway.NewFilter(identityFilter{})
	return h
}

// TestHotPathMySQLFiltered holds TestHotPathMySQL's repeat, prepared and
// stream budgets for a session under an identity filter (Ruling C31):
// every row read whole, every value passed through the filter. Against the
// fake database on loopback (Ruling C13); only with HOT_BUDGET=1 and alone.
func TestHotPathMySQLFiltered(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	db := benchDB(t, 1, 1)
	gw := benchGateway(t, db, identityFiltered(ruled(false)))
	t.Run("repeat", func(t *testing.T) {
		latencyBudget(t, textOps(benchPair(t, db.Addr, gw), repeatText), budgetP50, budgetP99)
	})
	t.Run("prepared", func(t *testing.T) {
		latencyBudget(t, preparedOps(t, benchPair(t, db.Addr, gw)), budgetP50, budgetP99)
	})
	t.Run("stream", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("the stream budget is measured on Linux only (TestHotPathMySQL)")
		}
		sdb := benchDB(t, streamRows, streamRowBytes)
		sgw := benchGateway(t, sdb, identityFiltered(gateway.SessionHooks{}))
		hotpath.BestOf(t, func() (bool, string) { return streamAttempt(t, benchPair(t, sdb.Addr, sgw)) })
	})
}
