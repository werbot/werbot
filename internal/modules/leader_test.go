package modules

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/sdk"
)

// startLeader starts module bg on pool whose only work is leader "main"
// running fn, until ctx ends.
func startLeader(ctx context.Context, t *testing.T, pool *pgxpool.Pool, fn func(ctx context.Context) error) {
	t.Helper()
	mod := sdk.Module{Name: "bg", Features: []sdk.Feature{sdk.FeatureSAML}, Init: func(ctx context.Context, h sdk.Host) error {
		h.Leader("main").Run(ctx, fn)
		return nil
	}}
	h := New(Config{Pool: pool, Logger: slog.New(slog.DiscardHandler), Grant: granted.fn, Mutating: map[string]bool{}}, []sdk.Module{mod})
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	require.NoError(t, h.Start(ctx, nil), "a module without jobs needs no River client")
	t.Cleanup(func() { h.waitLeaders() }) // before the database drop
}

func TestLeaderOwnConnection(t *testing.T) {
	pool, _ := dbtest.New(t)
	before := pool.Stat().AcquiredConns()
	running := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	startLeader(ctx, t, pool, func(ctx context.Context) error {
		close(running)
		<-ctx.Done()
		return nil
	})
	select {
	case <-running:
	case <-time.After(5 * time.Second):
		t.Fatal("leader did not run")
	}
	assert.Equal(t, before, pool.Stat().AcquiredConns(), "the leader holds no pool connection")
	assert.Equal(t, 1, leaderLocks(t, pool), "positive control: the lock is held")
}

func TestLeaderSingleHolder(t *testing.T) {
	pool, _ := dbtest.New(t)
	var active atomic.Int32
	var twice atomic.Bool
	holder := make(chan int, 2)
	cancels := make([]context.CancelFunc, 2)
	for i := range 2 {
		var ctx context.Context
		ctx, cancels[i] = context.WithCancel(t.Context())
		defer cancels[i]()
		startLeader(ctx, t, pool, func(ctx context.Context) error {
			if active.Add(1) > 1 {
				twice.Store(true)
			}
			holder <- i
			<-ctx.Done()
			active.Add(-1)
			return nil
		})
	}

	var first int
	select {
	case first = <-holder:
	case <-time.After(5 * time.Second):
		t.Fatal("no leader")
	}
	time.Sleep(2 * time.Second)
	assert.False(t, twice.Load(), "one leader in the cluster")

	cancels[first]()
	lost := time.Now()
	select {
	case next := <-holder:
		assert.Equal(t, 1-first, next)
		assert.LessOrEqual(t, time.Since(lost), LeaderRetry+time.Second, "failover")
	case <-time.After(LeaderRetry + 2*time.Second):
		t.Fatal("second server did not take over")
	}
	assert.False(t, twice.Load(), "never two leaders")
}

// TestLeaderPanicRetries: a panicking leader fn frees the lock and runs
// again after LeaderRetry; the server goes on.
func TestLeaderPanicRetries(t *testing.T) {
	pool, _ := dbtest.New(t)
	var calls atomic.Int32
	running := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	startLeader(ctx, t, pool, func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			panic("leader test panic")
		}
		close(running)
		<-ctx.Done()
		return nil
	})
	select {
	case <-running:
	case <-time.After(LeaderRetry + 3*time.Second):
		t.Fatal("leader did not run again after its panic")
	}
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, 1, leaderLocks(t, pool), "the lock is held again")
}

// TestGrantLossStopsLeadersDespiteBusyModule: module bga waits for a running
// job on grant loss; the leader of module bgb still stops within 5 s.
func TestGrantLossStopsLeadersDespiteBusyModule(t *testing.T) {
	pool, _ := dbtest.New(t)
	logger := slog.New(slog.DiscardHandler)
	started, release := make(chan struct{}, 1), make(chan struct{})
	var leading atomic.Bool
	var busyJobs sdk.Jobs
	saml := []sdk.Feature{sdk.FeatureSAML}
	busy := sdk.Module{Name: "bga", Features: saml, Init: func(_ context.Context, h sdk.Host) error {
		busyJobs = h.Jobs()
		busyJobs.AddWorker("bga.block", func(ctx context.Context, _ json.RawMessage) error {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		})
		return nil
	}}
	lead := sdk.Module{Name: "bgb", Features: saml, Init: func(ctx context.Context, h sdk.Host) error {
		h.Leader("main").Run(ctx, func(ctx context.Context) error {
			leading.Store(true)
			<-ctx.Done()
			leading.Store(false)
			return nil
		})
		return nil
	}}
	var g atomic.Pointer[grants]
	g.Store(&granted)
	host := New(Config{Pool: pool, Logger: logger, Mutating: map[string]bool{},
		Grant: func(f string) (bool, bool) { return g.Load().fn(f) }}, []sdk.Module{busy, lead})
	workers := river.NewWorkers()
	require.NoError(t, host.Init(t.Context(), http.NewServeMux(), workers))
	client, err := jobs.NewClient(pool, workers, nil, logger)
	require.NoError(t, err)
	require.NoError(t, client.Start(context.WithoutCancel(t.Context())))
	t.Cleanup(func() { _ = client.Stop(context.Background()) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); host.waitLeaders() })
	require.NoError(t, host.Start(ctx, client))

	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	require.NoError(t, busyJobs.Insert(t.Context(), tx, "bga.block", map[string]string{"org_id": "00000000-0000-7000-8000-000000000001"}, sdk.InsertOpts{}))
	require.NoError(t, tx.Commit(t.Context()))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("busy job did not start")
	}
	require.Eventually(t, leading.Load, 5*time.Second, 50*time.Millisecond, "positive control: bgb leads")

	g.Store(&unlicense)
	lost, applied := time.Now(), make(chan struct{})
	go func() { host.Apply(ctx); close(applied) }()
	assert.Eventually(t, func() bool { return !leading.Load() }, 5*time.Second, 20*time.Millisecond, "bgb leader stopped")
	assert.Less(t, time.Since(lost), 5*time.Second)
	close(release)
	select {
	case <-applied:
	case <-time.After(15 * time.Second):
		t.Fatal("Apply did not return")
	}
}
