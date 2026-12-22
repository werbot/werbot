package orglife

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// server starts River as one more server does.
func (r *jobRig) server(t *testing.T) *river.Client[pgx.Tx] {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(r.log, nil))
	workers := river.NewWorkers()
	river.AddWorker(workers, r.exports(r.replica(t)))
	c, err := jobs.NewClient(r.pool, workers, nil, logger, tenancy.Middleware(tenancy.SystemJobs, logger))
	require.NoError(t, err)
	require.NoError(t, c.Start(context.WithoutCancel(t.Context())))
	t.Cleanup(func() { _ = c.Stop(context.WithoutCancel(t.Context())) })
	return c
}

// enqueue queues the export of a; queue "" is the one for its organization.
func (r *jobRig) enqueue(t *testing.T, c *river.Client[pgx.Tx], a ExportArgs, queue string) {
	t.Helper()
	if queue == "" {
		var err error
		queue, err = r.stores.exportQueue(t.Context(), a.Org)
		require.NoError(t, err)
	}
	require.NoError(t, dbx.InOrg(t.Context(), r.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		_, err := c.InsertTx(t.Context(), tx, a, &river.InsertOpts{Queue: queue})
		return err
	}))
}

// jobs are queue, state, attempt and max_attempts of the jobs of a, the oldest first.
func (r *jobRig) jobs(t testing.TB, a ExportArgs) string {
	t.Helper()
	return one[string](t, r.rig, `SELECT coalesce(string_agg(concat_ws(' ', queue, state, attempt || '/' || max_attempts), '; ' ORDER BY id), '')
		FROM river_job WHERE args->>'export_id' = $1`, a.ExportID.String())
}

func (r *jobRig) waitJobs(t *testing.T, a ExportArgs, want string) {
	t.Helper()
	if !assert.Eventually(t, func() bool { return r.jobs(t, a) == want }, 40*time.Second, 50*time.Millisecond) {
		t.Fatalf("jobs: %s\nwant: %s\n%s", r.jobs(t, a), want, r.log)
	}
}

// wait ends with the job too, so that a failed test does not hang.
func wait(ctx context.Context, goOn <-chan struct{}) {
	select {
	case <-goOn:
	case <-ctx.Done():
	}
}

// TestExportQueues: a bucket that does not answer holds up no export of another
// organization, nor does a long export of the installation one to an own bucket.
func TestExportQueues(t *testing.T) {
	t.Parallel()
	t.Run("own bucket is slow", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		r.own(t)
		asked, goOn := make(chan struct{}, 9), make(chan struct{})
		r.fake.Intercept = func(http.ResponseWriter, *http.Request) bool { asked <- struct{}{}; <-goOn; return false }
		c := r.server(t)
		defer close(goOn)
		r.enqueue(t, c, r.ofA, "")
		<-asked
		r.enqueue(t, c, r.ofB, "")
		r.waitJobs(t, r.ofB, "org_export completed 1/5")
		assert.Contains(t, r.columns(t, r.ofB), "ready fs")
		assert.Equal(t, "org_export_own running 1/5", r.jobs(t, r.ofA))
	})
	t.Run("installation is slow", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		r.own(t)
		id := r.record(t, r.b, "fs", "of B")
		asked, goOn := make(chan struct{}, 9), make(chan struct{})
		r.rec.before = func(ctx context.Context, of uuid.UUID) {
			if of == id {
				asked <- struct{}{}
				wait(ctx, goOn)
			}
		}
		c := r.server(t)
		r.enqueue(t, c, r.ofB, "")
		<-asked
		r.enqueue(t, c, r.ofA, "")
		r.waitJobs(t, r.ofA, "org_export_own completed 1/5")
		assert.Contains(t, r.columns(t, r.ofA), "ready org:")
		assert.Equal(t, "org_export running 1/5", r.jobs(t, r.ofB))
		close(goOn)
		r.waitJobs(t, r.ofB, "org_export completed 1/5")
	})
}

// TestExportMoves: a job goes to the queue that fits the settings of the own
// bucket, once for each change of them, and keeps its attempts.
func TestExportMoves(t *testing.T) {
	t.Parallel()
	t.Run("bucket came", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		kind := r.own(t)
		r.enqueue(t, r.server(t), r.ofA, jobs.QueueOrgExport)
		r.waitJobs(t, r.ofA, "org_export completed 1/5; org_export_own completed 1/5")
		assert.Contains(t, r.columns(t, r.ofA), "ready "+kind)
		r.requireBUntouched(t)
	})
	t.Run("bucket went", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		r.enqueue(t, r.server(t), r.ofA, jobs.QueueOrgExportOwn)
		r.waitJobs(t, r.ofA, "org_export_own completed 1/5; org_export completed 1/5")
		assert.Contains(t, r.columns(t, r.ofA), "ready fs")
		r.requireBUntouched(t)
	})
	t.Run("bucket comes while it runs", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		r.record(t, r.a, "fs", "first")
		second := r.record(t, r.a, r.fake.settings().place(), "in the bucket")
		r.exec(t, "UPDATE session SET started_at = now() WHERE id = $1", second)
		c := r.server(t)
		r.during(func(context.Context) { r.own(t) })
		r.enqueue(t, c, r.ofA, "")
		r.waitJobs(t, r.ofA, "org_export completed 1/5; org_export_own completed 1/5")
		m, _, _ := r.open(t, r.ofA)
		assert.True(t, m.Complete)
		assert.Empty(t, r.stored(t), "the attempt in the first queue left nothing")
		assert.NotContains(t, r.log.String(), "is read again")
		r.requireBUntouched(t)
	})
	t.Run("attempts stay used", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		r.own(t)
		c := r.server(t)
		require.NoError(t, pgx.BeginFunc(t.Context(), r.sys, func(tx pgx.Tx) error { // no server sees the job before its attempts
			if _, err := c.InsertTx(t.Context(), tx, r.ofA, nil); err != nil {
				return err
			}
			_, err := tx.Exec(t.Context(), "UPDATE river_job SET attempt = 2 WHERE args->>'export_id' = $1", r.ofA.ExportID.String())
			return err
		}))
		r.waitJobs(t, r.ofA, "org_export completed 3/5; org_export_own completed 1/3")
		r.requireBUntouched(t)
	})
}

// TestExportNotTwice: with two servers River leaves an export alone that runs for
// hours, while it takes back the job of a server that crashed longer ago than the
// Timeout.
func TestExportNotTwice(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	id := r.record(t, r.a, "fs", "slow")
	var runs atomic.Int32
	asked, goOn := make(chan struct{}, 9), make(chan struct{})
	r.rec.before = func(ctx context.Context, of uuid.UUID) {
		if of == id {
			runs.Add(1)
			asked <- struct{}{}
			wait(ctx, goOn)
		}
	}
	first := r.server(t)
	r.enqueue(t, first, r.ofA, "")
	<-asked
	const began = "UPDATE river_job SET state = 'running', attempt = 1, attempted_at = now() - $2::interval WHERE args->>'export_id' = $1"
	r.enqueue(t, first, r.ofB, "") // waits for the only worker of server one
	r.exec(t, began, r.ofB.ExportID.String(), "6 hours 11 minutes")
	r.exec(t, began, r.ofA.ExportID.String(), "6 hours 5 minutes")
	r.server(t)
	r.exec(t, "DELETE FROM river_leader") // the next one looks for stuck jobs at once
	r.waitJobs(t, r.ofB, "org_export retryable 1/5")
	assert.Equal(t, "org_export running 1/5", r.jobs(t, r.ofA))
	close(goOn)
	r.waitJobs(t, r.ofA, "org_export completed 1/5")
	assert.EqualValues(t, 1, runs.Load())
	assert.Contains(t, r.columns(t, r.ofA), "ready fs")
	r.requireBUntouched(t)
}

// TestExportServerStops: a server that stops gives its export back without the
// attempt, and another one makes it.
func TestExportServerStops(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	r.record(t, r.a, "fs", "slow")
	asked := make(chan struct{})
	r.during(func(ctx context.Context) { close(asked); <-ctx.Done() })
	first := r.server(t)
	r.enqueue(t, first, r.ofA, "")
	<-asked
	require.NoError(t, first.Stop(t.Context()))
	assert.Equal(t, "org_export available 0/5", r.jobs(t, r.ofA))
	assert.Empty(t, r.stored(t))
	r.server(t)
	r.waitJobs(t, r.ofA, "org_export completed 1/5")
	assert.Contains(t, r.columns(t, r.ofA), "ready fs")
	r.requireBUntouched(t)
}

// TestExportQueue: the settings of an own bucket choose the queue, also when the
// plan sends new recordings elsewhere. Settings that cannot be read choose none.
func TestExportQueue(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	r.own(t)
	r.allow = func(context.Context, uuid.UUID) error { return sdk.ErrLimitReached }
	for org, want := range map[uuid.UUID]string{r.a.ID: jobs.QueueOrgExportOwn, r.b.ID: jobs.QueueOrgExport} {
		got, err := r.stores.exportQueue(t.Context(), org)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := r.stores.exportQueue(ctx, r.b.ID)
	require.Error(t, err)
	assert.Empty(t, got)
}
