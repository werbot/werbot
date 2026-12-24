package supportaccess

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/tenancy"
)

// TestExpireRunHasAnEnd: a run without a limit would keep every later one out.
func TestExpireRunHasAnEnd(t *testing.T) {
	assert.Equal(t, time.Minute, (&expireWorker{}).Timeout(nil))
}

// TestExpireJobDoesNotPileUp: while a run waits for several blocked organizations no
// second job is there, however many are asked for, and a failed run is not repeated:
// the next one is a new job. Once nobody blocks the accesses it ends them.
func TestExpireJobDoesNotPileUp(t *testing.T) {
	s := newStand(t)
	rs := []Request{s.active(t)}
	for _, name := range []string{"Olaf", "Ann", "Eve"} {
		c := dbtest.NewTenant(t, s.pool, strings.ToLower(name))
		rs = append(rs, s.active(t, by(s.newStaff(t, name)), func(in *NewRequest) { in.OrgID = c.ID }))
	}
	for _, r := range rs {
		s.timeUp(t, r)
	}
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background())                              //nolint:errcheck // done on success
	_, err = tx.Exec(t.Context(), "SELECT FROM organization FOR UPDATE") // the journal of each waits for it
	require.NoError(t, err)

	workers := river.NewWorkers()
	periodic := RegisterJobs(workers, s.svc)
	log := slog.New(slog.DiscardHandler)
	c, err := jobs.NewClient(s.pool, workers, periodic, log, tenancy.Middleware(tenancy.SystemJobs, log))
	require.NoError(t, err)
	require.NoError(t, c.Start(context.Background()))
	t.Cleanup(func() { _ = c.Stop(context.Background()) })
	jobsIn := func(states string) int {
		return one[int](t, s, "SELECT count(*) FROM river_job WHERE kind = 'support.expire' AND state::text = ANY(string_to_array($1, ','))", states)
	}
	const live = "available,pending,running,retryable,scheduled"
	require.Eventually(t, func() bool { return jobsIn("running") == 1 }, 20*time.Second, 10*time.Millisecond, "it runs when the server starts")
	for range 5 {
		res, err := c.Insert(t.Context(), ExpireArgs{}, nil)
		require.NoError(t, err)
		assert.True(t, res.UniqueSkippedAsDuplicate)
		assert.Equal(t, 1, jobsIn(live))
	}
	require.Eventually(t, func() bool { return jobsIn(live) == 0 }, 20*time.Second, 10*time.Millisecond)
	assert.Equal(t, 1, jobsIn("discarded"), "one attempt")
	for _, r := range rs {
		assert.Equal(t, statusActive, s.now(t, r.ID).Status)
	}

	require.NoError(t, tx.Rollback(t.Context()))
	_, err = c.Insert(t.Context(), ExpireArgs{}, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return jobsIn("completed") == 1 }, 20*time.Second, 10*time.Millisecond)
	for _, r := range rs {
		assert.Equal(t, "ended", s.now(t, r.ID).Status)
	}
	assert.Equal(t, jobs.QueueDefault, one[string](t, s, "SELECT min(queue) FROM river_job WHERE kind = 'support.expire' HAVING min(queue) = max(queue)"))
}
