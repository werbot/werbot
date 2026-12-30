package jobs_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
)

type pingArgs struct {
	Msg string `json:"msg"`
}

func (pingArgs) Kind() string { return "test_ping" }

type pingWorker struct {
	river.WorkerDefaults[pingArgs]
	done chan string
}

func (w *pingWorker) Work(_ context.Context, j *river.Job[pingArgs]) error {
	w.done <- j.Args.Msg
	return nil
}

type blockArgs struct{}

func (blockArgs) Kind() string                 { return "test_block" }
func (blockArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueEmail} }

type blockWorker struct {
	river.WorkerDefaults[blockArgs]
	started, release chan struct{}
}

func (w *blockWorker) Work(ctx context.Context, _ *river.Job[blockArgs]) error {
	w.started <- struct{}{}
	select {
	case <-w.release:
	case <-ctx.Done():
	}
	return nil
}

func TestMigrateIdempotent(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	require.NoError(t, jobs.Migrate(ctx, pool))
	var n int
	require.NoError(t, sys.QueryRow(ctx, "SELECT count(*) FROM river_job").Scan(&n))
	assert.Equal(t, 0, n)
}

func TestClientRunsJob(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	ping := &pingWorker{done: make(chan string, 1)}
	workers := river.NewWorkers()
	river.AddWorker(workers, ping)
	client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(ctx) })

	_, err = client.Insert(ctx, pingArgs{Msg: "hi"}, nil)
	require.NoError(t, err)
	select {
	case msg := <-ping.done:
		assert.Equal(t, "hi", msg)
	case <-time.After(5 * time.Second):
		t.Fatal("job did not run")
	}
}

func TestEmailQueueDoesNotStarveDefault(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	ping := &pingWorker{done: make(chan string, 1)}
	block := &blockWorker{started: make(chan struct{}, 3), release: make(chan struct{})}
	workers := river.NewWorkers()
	river.AddWorker(workers, ping)
	river.AddWorker(workers, block)
	client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(ctx) })
	t.Cleanup(func() { close(block.release) }) // LIFO: workers are released before Stop

	for range 3 {
		_, err = client.Insert(ctx, blockArgs{}, nil)
		require.NoError(t, err)
	}
	for range 2 {
		select {
		case <-block.started:
		case <-time.After(5 * time.Second):
			t.Fatal("email worker did not start")
		}
	}
	select {
	case <-block.started:
		t.Fatal("third email job started: email MaxWorkers must be 2")
	case <-time.After(time.Second):
	}

	_, err = client.Insert(ctx, pingArgs{Msg: "hi"}, nil)
	require.NoError(t, err)
	select {
	case msg := <-ping.done:
		assert.Equal(t, "hi", msg)
	case <-time.After(5 * time.Second):
		t.Fatal("default job starved by email queue")
	}

	// The ping job may still be finishing: wait until only email jobs run.
	running := func() map[string]int {
		rows, err := sys.Query(ctx, "SELECT queue, count(*) FROM river_job WHERE state = 'running' GROUP BY queue")
		require.NoError(t, err)
		got, err := pgx.CollectRows(rows, pgx.RowToMap)
		require.NoError(t, err)
		m := map[string]int{}
		for _, r := range got {
			m[r["queue"].(string)] = int(r["count"].(int64))
		}
		return m
	}
	assert.Eventually(t, func() bool { return len(running()) == 1 }, 5*time.Second, 50*time.Millisecond)
	assert.Equal(t, map[string]int{"email": 2}, running())
}

func TestFeedsQueueRunsJobs(t *testing.T) { assertQueueRunsJobs(t, jobs.QueueFeeds) }

func TestMaintenanceQueueRunsJobs(t *testing.T) { assertQueueRunsJobs(t, jobs.QueueMaintenance) }

func assertQueueRunsJobs(t *testing.T, queue string) {
	t.Helper()
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	ping := &pingWorker{done: make(chan string, 1)}
	workers := river.NewWorkers()
	river.AddWorker(workers, ping)
	client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(ctx) })

	_, err = client.Insert(ctx, pingArgs{Msg: queue}, &river.InsertOpts{Queue: queue})
	require.NoError(t, err)
	select {
	case msg := <-ping.done:
		assert.Equal(t, queue, msg)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s job did not run", queue)
	}
}

// TestQueuesOfTwoWorkers: the idp, the recordings and the queues of own buckets
// run jobs, at most two at a time.
func TestQueuesOfTwoWorkers(t *testing.T) {
	for _, queue := range []string{jobs.QueueIdP, jobs.QueueRecordings, jobs.QueueQuerylogOwn, jobs.QueueOrgExportOwn} {
		t.Run(queue, func(t *testing.T) { assertWorkers(t, queue, 2) })
	}
}

// TestOwnLockQueueFourWorkers: two for one organization, two for the others.
func TestOwnLockQueueFourWorkers(t *testing.T) { assertWorkers(t, jobs.QueueRecordingsOwn, 4) }

// TestOrgExportQueueOfOneWorker: organizations are exported one after another.
func TestOrgExportQueueOfOneWorker(t *testing.T) { assertWorkers(t, jobs.QueueOrgExport, 1) }

func assertWorkers(t *testing.T, queue string, most int) {
	t.Helper()
	assertQueueRunsJobs(t, queue)

	pool, _ := dbtest.New(t)
	ctx := context.Background()
	block := &blockWorker{started: make(chan struct{}, most+1), release: make(chan struct{})}
	workers := river.NewWorkers()
	river.AddWorker(workers, block)
	client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(ctx) })
	t.Cleanup(func() { close(block.release) }) // LIFO: workers are released before Stop

	for range most + 1 {
		_, err = client.Insert(ctx, blockArgs{}, &river.InsertOpts{Queue: queue})
		require.NoError(t, err)
	}
	for range most {
		select {
		case <-block.started:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not start")
		}
	}
	select {
	case <-block.started:
		t.Fatalf("another job started: MaxWorkers must be %d", most)
	case <-time.After(time.Second):
	}
}

func TestExportQueueRunsJobs(t *testing.T) { assertQueueRunsJobs(t, jobs.QueueExport) }

// TestClientRescuesStuckJob: a job left running by a crashed replica for
// longer than RescueStuckJobsAfter runs again, well before River's 1 h default.
func TestClientRescuesStuckJob(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	ping := &pingWorker{done: make(chan string, 1)}
	workers := river.NewWorkers()
	river.AddWorker(workers, ping)
	client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	res, err := client.Insert(ctx, pingArgs{Msg: "stuck"}, nil)
	require.NoError(t, err)
	_, err = sys.Exec(ctx, `UPDATE river_job SET state = 'running', attempt = 1, attempted_by = '{dead-replica}',
		attempted_at = now() - $2::interval WHERE id = $1`, res.Job.ID, (jobs.RescueStuckJobsAfter + time.Minute).String())
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(ctx) })
	select {
	case msg := <-ping.done:
		assert.Equal(t, "stuck", msg)
	case <-time.After(60 * time.Second):
		t.Fatal("the stuck job was not rescued")
	}
}

type waitArgs struct{}

func (waitArgs) Kind() string { return "test_wait" }

// waitWorker works until its job is cancelled, like a delivery to a stalled receiver.
type waitWorker struct {
	river.WorkerDefaults[waitArgs]
	started chan struct{}
}

func (w *waitWorker) Work(ctx context.Context, _ *river.Job[waitArgs]) error {
	w.started <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

// TestStopCancelsRunningJobs: Stop waits SoftStopTimeout for running jobs,
// then cancels them; the job is put back to available, not left running for
// the rescuer, and Stop returns (Ruling T11-c).
func TestStopCancelsRunningJobs(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	w := &waitWorker{started: make(chan struct{}, 1)}
	workers := river.NewWorkers()
	river.AddWorker(workers, w)
	client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	res, err := client.Insert(ctx, waitArgs{}, nil)
	require.NoError(t, err)
	<-w.started

	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, client.Stop(sctx), "Stop returns once the job is cancelled")
	assert.Less(t, time.Since(start), jobs.SoftStopTimeout+2*time.Second)
	var state string
	require.NoError(t, sys.QueryRow(ctx, "SELECT state FROM river_job WHERE id = $1", res.Job.ID).Scan(&state))
	assert.Equal(t, "available", state)
}
