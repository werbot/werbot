package audit_test

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestRegisterRetentionJobs: audit.partitions runs at start and recreates a
// missing partition; both jobs are periodic in the maintenance queue.
func TestRegisterRetentionJobs(t *testing.T) {
	pool, _ := dbtest.New(t)
	dropLast(t, pool)
	ctx := context.Background()
	workers := river.NewWorkers()
	c, err := jobs.NewClient(pool, workers, audit.RegisterJobs(workers, pool, 720*time.Hour, nil, nil, metrics.NewRegistry(), slog.New(slog.DiscardHandler)),
		slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, c.Start(ctx))
	t.Cleanup(func() { _ = c.Stop(ctx) })

	last := monthNames(t, pool, "query_event")[3]
	assert.Eventually(t, func() bool { return slices.Contains(partitions(t, pool, "query_event"), last) },
		10*time.Second, 50*time.Millisecond, "audit.partitions runs on start")

	assert.True(t, c.PeriodicJobs().RemoveByID("audit.partitions"))
	assert.True(t, c.PeriodicJobs().RemoveByID("audit.retention"))
	assert.Equal(t, "audit.partitions", audit.PartitionsArgs{}.Kind())
	assert.Equal(t, "audit.retention", audit.RetentionArgs{}.Kind())
	assert.Equal(t, jobs.QueueMaintenance, audit.PartitionsArgs{}.InsertOpts().Queue)
	assert.Equal(t, jobs.QueueMaintenance, audit.RetentionArgs{}.InsertOpts().Queue)
}
