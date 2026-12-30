package inventory_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/tenancy"
)

// The job of an organization carries its id, runs in the maintenance queue
// and is queued once while one is live; a finished one does not block the next.
func TestVersionNoticeArgs(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	args := inventory.VersionNoticeArgs{Org: a}
	assert.Equal(t, "gateway.version_notice", args.Kind())
	assert.Equal(t, jobs.QueueMaintenance, args.InsertOpts().Queue)
	assert.Equal(t, 4, args.InsertOpts().Priority, "the lowest, below the other maintenance jobs")
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	org, ok := tenancy.ArgsOrg(raw)
	assert.True(t, ok)
	assert.Equal(t, a, org)
	assert.False(t, tenancy.SystemJobs[args.Kind()], "an organization kind")

	e := setup(t)
	client, err := river.NewClient(riverpgxv5.New(e.pool), &river.Config{}) // insert only
	require.NoError(t, err)
	first, err := client.Insert(context.Background(), args, nil)
	require.NoError(t, err)
	again, err := client.Insert(context.Background(), args, nil)
	require.NoError(t, err)
	assert.True(t, again.UniqueSkippedAsDuplicate, "the same organization while the job is live")
	assert.Equal(t, 4, first.Job.Priority)
	_, err = e.pool.Exec(context.Background(),
		"UPDATE river_job SET state = 'retryable', attempt = 1, scheduled_at = now() + interval '1 hour' WHERE id = $1", first.Job.ID)
	require.NoError(t, err)
	retry, err := client.Insert(context.Background(), args, nil)
	require.NoError(t, err)
	assert.True(t, retry.UniqueSkippedAsDuplicate, "a job waiting for its retry is live")
	foreign, err := client.Insert(context.Background(), inventory.VersionNoticeArgs{Org: b}, nil)
	require.NoError(t, err)
	assert.False(t, foreign.UniqueSkippedAsDuplicate, "another organization is another job")
	_, err = e.pool.Exec(context.Background(), "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE id = $1", first.Job.ID)
	require.NoError(t, err)
	next, err := client.Insert(context.Background(), args, nil)
	require.NoError(t, err)
	assert.False(t, next.UniqueSkippedAsDuplicate, "a finished job does not block the next day's")
}

// The worker of River sends the letter in the organization of the job's args.
func TestVersionNoticeWorker(t *testing.T) {
	e := noticeSetup(t)
	e.instance(t, e.org, dbtest.Gateway(t, e.pool, e.org, "edge"), "web-1", "1.3.0", "1 hour")
	workers := river.NewWorkers()
	inventory.RegisterVersionNotice(workers, e.n)
	log := slog.New(slog.DiscardHandler)
	c, err := jobs.NewClient(e.pool, workers, nil, log, tenancy.Middleware(tenancy.SystemJobs, log))
	require.NoError(t, err)
	require.NoError(t, c.Start(context.Background()))
	t.Cleanup(func() { _ = c.Stop(context.Background()) })
	res, err := c.Insert(context.Background(), inventory.VersionNoticeArgs{Org: e.org}, nil)
	require.NoError(t, err)
	assert.Eventually(t, func() bool {
		j, err := c.JobGet(context.Background(), res.Job.ID)
		return err == nil && j.State == rivertype.JobStateCompleted
	}, 20*time.Second, 50*time.Millisecond)
	assert.Equal(t, []string{"owner@a.example.test"}, e.mails.To("gateway_version_notice"))
}
