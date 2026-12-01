package export

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestExportRescuesCrashedJob: the audit.export job of a crashed replica
// stays running and, being unique while running, blocks the schedule for
// its sink. River rescues it after jobs.RescueStuckJobsAfter and the sink
// delivers again (Ruling T11-a2).
func TestExportRescuesCrashedJob(t *testing.T) {
	e := newRunEnv(t)
	e.deps.Metrics, e.deps.WebURL = metrics.NewRegistry(), "https://werbot.test"
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	ev := e.event(t, "team.create")

	workers := river.NewWorkers()
	client, err := jobs.NewClient(e.pool, workers, RegisterJobs(workers, e.deps), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	ctx := context.Background()
	res, err := client.Insert(ctx, ExportArgs{Org: e.org, SinkID: sink}, nil)
	require.NoError(t, err)
	// the replica that took it died a moment past the rescue threshold
	_, err = e.pool.Exec(ctx, `UPDATE river_job SET state = 'running', attempt = 1, attempted_by = '{dead-replica}',
		attempted_at = now() - $2::interval WHERE id = $1`, res.Job.ID, (jobs.RescueStuckJobsAfter + time.Minute).String())
	require.NoError(t, err)

	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(context.Background()) })
	assert.Eventually(t, func() bool { return slices.Contains(h.all(), ev) }, 60*time.Second, 100*time.Millisecond,
		"the sink delivers after the stuck job is rescued")
}
