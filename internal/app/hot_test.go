package app

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// remoteQueryOverhead times n repeated db_query "SELECT 1" calls through
// /mcp of replica B and n direct "SELECT 1" on the target, interleaved, and
// returns what /mcp adds to the p99 (spec 13 §4.1: a warm run's repeated
// call, the gateway and its tunnel on replica A).
func remoteQueryOverhead(t *testing.T, c *remoteClient, tg pgTarget, n int) time.Duration {
	t.Helper()
	ctx := context.Background()
	via, direct := make([]time.Duration, n), make([]time.Duration, n)
	for i := range n {
		start := time.Now()
		require.Equal(t, dbquery.StatusOK, c.query(t, "SELECT 1").Status)
		via[i] = time.Since(start)
		start = time.Now()
		var one int
		require.NoError(t, tg.pool.QueryRow(ctx, "SELECT 1").Scan(&one))
		direct[i] = time.Since(start)
	}
	t.Logf("p50 %v over %v, p99 %v over %v", hotpath.Pct(via, 50), hotpath.Pct(direct, 50), hotpath.Pct(via, 99), hotpath.Pct(direct, 99))
	return hotpath.Pct(via, 99) - hotpath.Pct(direct, 99)
}

// TestHotPathRemoteDBQueryWarm holds the 10 ms budget of a repeated
// db_query of a warm run through /mcp over a direct query, best of 3; it
// runs only with HOT_BUDGET=1 and alone.
func TestHotPathRemoteDBQueryWarm(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	tg := newPGTarget(t) // before the stack: it drops after replica B and the gateway stopped
	s, _, r := remoteStack(t)
	db := s.addDB(t, tg)
	s.readonlyStatus(t, db, "ok")
	s.denyDestructiveSQL(t, db, tg) // the verified credential has reached the gateway snapshot
	hotpath.BestOf(t, func() (bool, string) {
		c := r.connect(t)                 // a client session per attempt: each makes fewer calls than its 600 a minute
		remoteQueryOverhead(t, c, tg, 20) // the run, its warm session and the pools
		d := remoteQueryOverhead(t, c, tg, 300)
		return d <= 10*time.Millisecond, fmt.Sprintf("added p99 %v", d)
	})
}
