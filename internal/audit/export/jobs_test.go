package export

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
)

func TestBackoff(t *testing.T) {
	for attempt, want := range map[int]time.Duration{
		0: 5 * time.Second, 1: 5 * time.Second, 2: 10 * time.Second, 10: 2560 * time.Second, 11: time.Hour, 1000: time.Hour,
	} {
		assert.Equal(t, want, Backoff(attempt), "attempt %d", attempt)
	}
}

func TestExportArgsInsertOpts(t *testing.T) {
	o := ExportArgs{}.InsertOpts()
	assert.Equal(t, "audit.export", ExportArgs{}.Kind())
	assert.Equal(t, jobs.QueueExport, o.Queue)
	assert.Equal(t, math.MaxInt16, o.MaxAttempts)
	assert.True(t, o.UniqueOpts.ByArgs)
	assert.ElementsMatch(t, []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending,
		rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled}, o.UniqueOpts.ByState,
		"completed, discarded and cancelled jobs do not block the next one")
	assert.Equal(t, "audit.export.schedule", ScheduleArgs{}.Kind())
	assert.Equal(t, jobs.QueueExport, ScheduleArgs{}.InsertOpts().Queue)
}

func TestExportWorkerRetryAfter(t *testing.T) {
	for after, want := range map[time.Duration]time.Duration{
		2 * time.Hour: time.Hour, 30 * time.Second: 30 * time.Second, 0: 5 * time.Second, time.Second: 5 * time.Second,
	} {
		snooze, ok := errors.AsType[*river.JobSnoozeError](snoozeOn(&RetryAfterError{After: after}))
		require.True(t, ok, "after %s", after)
		assert.Equal(t, want, snooze.Duration, "after %s", after)
	}
	other := errors.New("webhook: status 500")
	assert.Equal(t, other, snoozeOn(other))
	assert.NoError(t, snoozeOn(nil))
	w := &exportWorker{}
	next := w.NextRetry(&river.Job[ExportArgs]{JobRow: &rivertype.JobRow{Attempt: 2}})
	assert.WithinDuration(t, time.Now().Add(10*time.Second), next, time.Second)
}

// TestExportWorkerTimeout: one job covers runBudget plus the longest kind
// Timeout (5m30s) and stays below RescueStuckJobsAfter (Ruling C9).
func TestExportWorkerTimeout(t *testing.T) {
	assert.Equal(t, 7*time.Minute, (&exportWorker{}).Timeout(nil))
	assert.Less(t, 7*time.Minute, jobs.RescueStuckJobsAfter)
}

// scheduleEnv is a runEnv with a River client to insert jobs; the client
// never starts, so the jobs stay where schedule put them.
func scheduleEnv(t *testing.T) (*runEnv, *river.Client[pgx.Tx]) {
	t.Helper()
	e := newRunEnv(t)
	e.deps.Metrics = metrics.NewRegistry()
	e.deps.WebURL = "https://werbot.test"
	workers := river.NewWorkers()
	RegisterJobs(workers, e.deps)
	client, err := jobs.NewClient(e.pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return e, client
}

func exportJobs(t *testing.T, e *runEnv, states string) []string {
	t.Helper()
	rows, err := e.sys.Query(context.Background(),
		"SELECT args::text FROM river_job WHERE kind = 'audit.export' AND state::text = ANY(string_to_array($1, ',')) ORDER BY id", states)
	require.NoError(t, err)
	args, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return args
}

func TestScheduleEnqueuesEnabled(t *testing.T) {
	e, client := scheduleEnv(t)
	h := newHook(t)
	a := e.webhookSink(t, h, "native")
	other := e.otherOrg(t)
	b := other.webhookSink(t, h, "native")
	off := e.webhookSink(t, h, "native")
	_, err := e.sys.Exec(t.Context(), "UPDATE audit_sink SET enabled = false WHERE id = $1", off)
	require.NoError(t, err)

	require.NoError(t, schedule(t.Context(), e.deps, client))
	got := exportJobs(t, e, "available")
	require.Len(t, got, 2)
	for i, want := range [][2]uuid.UUID{{e.org, a}, {other.org, b}} {
		assert.JSONEq(t, `{"org_id":"`+want[0].String()+`","sink_id":"`+want[1].String()+`"}`, got[i], "ids only, of the sink's organization")
	}
	require.NoError(t, schedule(t.Context(), e.deps, client))
	assert.Len(t, exportJobs(t, e, "available"), 2, "unique while queued")

	_, err = e.sys.Exec(t.Context(), "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE kind = 'audit.export'")
	require.NoError(t, err)
	require.NoError(t, schedule(t.Context(), e.deps, client))
	assert.Len(t, exportJobs(t, e, "available"), 2, "a completed job does not block the next")
	assert.Len(t, exportJobs(t, e, "completed"), 2)
}
