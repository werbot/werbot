package jobs_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// kindsSeen is a worker middleware that records the kind of every job it wraps.
type kindsSeen struct {
	river.MiddlewareDefaults
	kinds chan string
}

func (m *kindsSeen) Work(ctx context.Context, job *rivertype.JobRow, doInner func(context.Context) error) error {
	m.kinds <- job.Kind
	return doInner(ctx)
}

func TestClientWorkerMiddleware(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	ping := &pingWorker{done: make(chan string, 1)}
	workers := river.NewWorkers()
	river.AddWorker(workers, ping)
	mw := &kindsSeen{kinds: make(chan string, 1)}
	client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler), mw)
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(ctx) })

	_, err = client.Insert(ctx, pingArgs{Msg: "hi"}, nil)
	require.NoError(t, err)
	select {
	case kind := <-mw.kinds:
		assert.Equal(t, "test_ping", kind)
	case <-time.After(5 * time.Second):
		t.Fatal("the middleware did not wrap the job")
	}
	select {
	case msg := <-ping.done:
		assert.Equal(t, "hi", msg, "the middleware runs the worker")
	case <-time.After(5 * time.Second):
		t.Fatal("job did not run")
	}
}
