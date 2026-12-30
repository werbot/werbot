package orgdomain_test

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/tenancy"
)

// client is a River client over the stand with the org_domain.check worker and
// tenancy.Middleware as the server wires them.
func (s *stand) client(t *testing.T) *river.Client[pgx.Tx] {
	t.Helper()
	workers := river.NewWorkers()
	periodic := orgdomain.RegisterJobs(workers, s.svc)
	require.Len(t, periodic, 1)
	log := slog.New(slog.DiscardHandler)
	c, err := jobs.NewClient(s.pool, workers, periodic, log, tenancy.Middleware(tenancy.SystemJobs, log))
	require.NoError(t, err)
	return c
}

// TestCheckJobRegistered: org_domain.check runs every hour and at start, in the
// maintenance queue, with a timeout below the rescue time of River; the
// middleware lets it run without an organization. A client works it end to end.
func TestCheckJobRegistered(t *testing.T) {
	assert.Equal(t, "org_domain.check", orgdomain.CheckArgs{}.Kind())
	assert.Equal(t, jobs.QueueMaintenance, orgdomain.CheckArgs{}.InsertOpts().Queue)
	assert.Equal(t, 9*time.Minute, (&orgdomain.CheckWorker{}).Timeout(nil))
	assert.Less(t, orgdomain.CheckTimeout, jobs.RescueStuckJobsAfter)
	assert.Equal(t, time.Hour, orgdomain.CheckEvery)
	assert.Equal(t, 24*time.Hour, orgdomain.RecheckEvery)
	assert.True(t, tenancy.SystemJobs["org_domain.check"])

	s := newStand(t)
	now := time.Now()
	s.state(t, s.a.DomainID, now, 2*day, 7*day)
	c := s.client(t)
	require.NoError(t, c.Start(t.Context()))
	t.Cleanup(func() { _ = c.Stop(context.WithoutCancel(t.Context())) })

	states := func() []rivertype.JobState {
		list, err := c.JobList(t.Context(), river.NewJobListParams().Kinds("org_domain.check"))
		require.NoError(t, err)
		var out []rivertype.JobState
		for _, j := range list.Jobs {
			out = append(out, j.State)
		}
		return out
	}
	assert.Eventually(t, func() bool { return slices.Equal(states(), []rivertype.JobState{rivertype.JobStateCompleted}) },
		20*time.Second, 50*time.Millisecond, "the run at start completes")
	assert.Nil(t, s.rows(t, s.a.ID)[0].VerifiedAt, "it ended the verification 7 days after the first miss")
	assert.Nil(t, s.rows(t, s.a.ID)[0].MissingSince)
	assert.NotNil(t, s.rows(t, s.b.ID)[0].VerifiedAt, "a fresh domain of another organization stays")
	assert.True(t, c.PeriodicJobs().RemoveByID("org_domain.check"))
}

// TestCheckJobUnique: a second run is not queued while one is live (two runs
// would hold both maintenance workers), but once the last one has finished, or
// failed and waits for its retry, the next one is.
func TestCheckJobUnique(t *testing.T) {
	s := newStand(t)
	idle := s.client(t) // not started: its first job stays available
	first, err := idle.Insert(t.Context(), orgdomain.CheckArgs{}, nil)
	require.NoError(t, err)
	assert.False(t, first.UniqueSkippedAsDuplicate)
	second, err := idle.Insert(t.Context(), orgdomain.CheckArgs{}, nil)
	require.NoError(t, err)
	assert.True(t, second.UniqueSkippedAsDuplicate, "one live run")
	assert.Equal(t, first.Job.ID, second.Job.ID)

	_, err = s.pool.Exec(t.Context(), `UPDATE river_job SET state = 'retryable', attempt = 8, scheduled_at = now() + interval '44 hours' WHERE id = $1`, first.Job.ID)
	require.NoError(t, err)
	retry, err := idle.Insert(t.Context(), orgdomain.CheckArgs{}, nil)
	require.NoError(t, err)
	assert.False(t, retry.UniqueSkippedAsDuplicate, "a failed run waiting for its retry does not block the next")
	assert.NotEqual(t, first.Job.ID, retry.Job.ID)

	c := s.client(t)
	c.PeriodicJobs().Clear() // the run at start would be a live one beside those of the test
	require.NoError(t, c.Start(t.Context()))
	t.Cleanup(func() { _ = c.Stop(context.WithoutCancel(t.Context())) })
	assert.Eventually(t, func() bool {
		j, err := c.JobGet(t.Context(), retry.Job.ID)
		return err == nil && j.State == rivertype.JobStateCompleted
	}, 20*time.Second, 50*time.Millisecond)
	next, err := c.Insert(t.Context(), orgdomain.CheckArgs{}, nil)
	require.NoError(t, err)
	assert.False(t, next.UniqueSkippedAsDuplicate, "a finished run does not block the next")
}
