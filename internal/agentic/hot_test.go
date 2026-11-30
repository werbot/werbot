package agentic_test

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// sessionRunP99 is the p99 of n RunForSession calls on a live run.
func sessionRunP99(t *testing.T, svc *agentic.Service, org, session uuid.UUID, n int) time.Duration {
	t.Helper()
	lat := make([]time.Duration, n)
	for i := range lat {
		start := time.Now()
		if _, err := svc.RunForSession(bg, org, session, "claude-code"); err != nil {
			t.Fatal(err)
		}
		lat[i] = time.Since(start)
	}
	slices.Sort(lat)
	return lat[n*99/100]
}

// TestHotPathRunForSessionWarm holds the 2 ms budget of
// BenchmarkRunForSessionWarm, best of 3; it runs only with HOT_BUDGET=1 and alone.
func TestHotPathRunForSessionWarm(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	svc := agentic.New(pool, &dbtest.Mails{}, agentic.Config{})
	_, session := mcpSession(t, pool, f)
	_, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	var results []time.Duration
	for range 3 {
		p99 := sessionRunP99(t, svc, f.OrgID, session, 1000)
		t.Logf("p99 %v", p99)
		if p99 <= 2*time.Millisecond {
			return
		}
		results = append(results, p99)
	}
	t.Errorf("over the 2 ms budget in 3 attempts: %v", results)
}
