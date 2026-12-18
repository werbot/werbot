package modules

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

const bgChannel = "werbot_test_bg"

var (
	granted   = grants{sdk.FeatureSAML: {Enforce: true, Configure: true}}
	unlicense = grants{}
)

// bgProbe counts what module bg ran.
type bgProbe struct {
	works, ticks, leads, subs, hooks atomic.Int32
	leading                          atomic.Bool
	args                             atomic.Value // json.RawMessage of the last bg.work
}

// bgEnv is module bg on a started River client and NOTIFY listener.
type bgEnv struct {
	pool  *pgxpool.Pool
	sys   *pgxpool.Pool // werbot_system: test SQL
	host  *Host
	jobs  sdk.Jobs
	grant atomic.Pointer[grants]
	p     bgProbe
}

func (e *bgEnv) set(g grants) { e.grant.Store(&g) }

// bgModule registers one of each kind of background work.
func (e *bgEnv) bgModule() sdk.Module {
	return sdk.Module{Name: "bg", Features: []sdk.Feature{sdk.FeatureSAML}, Init: func(ctx context.Context, h sdk.Host) error {
		e.jobs = h.Jobs()
		e.jobs.AddWorker("bg.work", func(_ context.Context, args json.RawMessage) error {
			e.p.args.Store(args)
			e.p.works.Add(1)
			return nil
		})
		e.jobs.AddWorker("bg.tick", func(context.Context, json.RawMessage) error { e.p.ticks.Add(1); return nil })
		e.jobs.Periodic("bg.tick", time.Second, nil)
		h.Leader("main").Run(ctx, func(ctx context.Context) error {
			e.p.leads.Add(1)
			e.p.leading.Store(true)
			<-ctx.Done()
			e.p.leading.Store(false)
			return nil
		})
		h.Subscribe(bgChannel, func(context.Context, string) { e.p.subs.Add(1) })
		h.OnLicenseChange(func(context.Context) { e.p.hooks.Add(1) })
		return nil
	}}
}

// startBG starts module bg with grant g and waits until the NOTIFY listener runs.
func startBG(t *testing.T, g grants) *bgEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	e := &bgEnv{pool: pool, sys: dbtest.SystemPool(t, pool)}
	e.set(g)
	logger := slog.New(slog.DiscardHandler)
	subs := map[string]func(string){}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := Config{Pool: pool, Logger: logger, Mutating: map[string]bool{},
		Grant: func(f string) (bool, bool) { return e.grant.Load().fn(f) },
		Subscribe: func(_, ch string, fn func(context.Context, string)) {
			subs[ch] = func(p string) { fn(ctx, p) }
		}}
	e.host = New(cfg, []sdk.Module{e.bgModule()})
	workers := river.NewWorkers()
	require.NoError(t, e.host.Init(t.Context(), http.NewServeMux(), workers))
	client, err := jobs.NewClient(pool, workers, nil, logger)
	require.NoError(t, err)
	require.NoError(t, client.Start(context.WithoutCancel(ctx)))
	t.Cleanup(func() { _ = client.Stop(context.Background()) })

	ready, listened := make(chan struct{}, 1), make(chan struct{})
	go func() {
		defer close(listened)
		_ = pgnotify.Listen(ctx, pool, subs, func() { ready <- struct{}{} }, func() {})
	}()
	t.Cleanup(func() { cancel(); e.host.waitLeaders(); <-listened }) // before client.Stop and the database drop
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("listener did not start")
	}
	require.NoError(t, e.host.Start(ctx, client))
	return e
}

// insert enqueues bg.work with {"n":1} of an organization and returns its id.
func (e *bgEnv) insert(t *testing.T) int64 {
	t.Helper()
	tx, err := e.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	require.NoError(t, e.jobs.Insert(t.Context(), tx, "bg.work", map[string]any{"n": 1, "org_id": "00000000-0000-7000-8000-000000000001"}, sdk.InsertOpts{}))
	var id int64
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT max(id) FROM river_job WHERE kind = 'bg.work'`).Scan(&id))
	require.NoError(t, tx.Commit(t.Context()))
	return id
}

func (e *bgEnv) jobState(t *testing.T, id int64) string {
	t.Helper()
	var state string
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT state FROM river_job WHERE id = $1`, id).Scan(&state))
	return state
}

func (e *bgEnv) tickRows(t *testing.T) (n int) {
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT count(*) FROM river_job WHERE kind = 'bg.tick'`).Scan(&n))
	return n
}

func (e *bgEnv) notify(t *testing.T) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), `SELECT pg_notify($1, 'x')`, bgChannel)
	require.NoError(t, err)
}

// queue returns whether river_queue has ee_bg and whether it is paused.
func (e *bgEnv) queue(t *testing.T) (exists, paused bool) {
	t.Helper()
	var n int
	var p *bool
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT count(*), bool_or(paused_at IS NOT NULL)
		FROM river_queue WHERE name = 'ee_bg'`).Scan(&n, &p))
	return n == 1, p != nil && *p
}

// leaderLocks counts the advisory locks of leader bg/main in the current database.
func leaderLocks(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 1 AND granted
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND ((classid::bigint << 32) | objid::bigint) = hashtextextended('werbot_leader:bg/main', 0)`).Scan(&n))
	return n
}

// producers counts the running River producers: one fetch loop each.
func producers() int {
	buf := make([]byte, 8<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "river.(*producer).fetchAndRunLoop(")
}

// quiet waits d and asserts nothing of module bg ran meanwhile.
func (e *bgEnv) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	ticks, works, leads, subs := e.p.ticks.Load(), e.p.works.Load(), e.p.leads.Load(), e.p.subs.Load()
	e.notify(t)
	time.Sleep(d)
	assert.Equal(t, ticks, e.p.ticks.Load(), "no periodic job")
	assert.Equal(t, works, e.p.works.Load(), "no job")
	assert.Equal(t, leads, e.p.leads.Load(), "no leader")
	assert.Equal(t, subs, e.p.subs.Load(), "no subscription call")
}

// running asserts within 5 s that module bg works: job id done, a tick,
// the leader holding its lock and a NOTIFY delivered.
func (e *bgEnv) running(t *testing.T, id int64) {
	t.Helper()
	subs := e.p.subs.Load()
	e.notify(t)
	assert.Eventually(t, func() bool { return e.jobState(t, id) == "completed" }, 5*time.Second, 50*time.Millisecond, "inserted job ran")
	assert.Eventually(t, func() bool { return e.p.ticks.Load() >= 1 }, 5*time.Second, 50*time.Millisecond, "periodic job ran")
	assert.Eventually(t, func() bool { return e.p.leading.Load() && leaderLocks(t, e.pool) == 1 }, 5*time.Second, 50*time.Millisecond, "leader runs")
	assert.Eventually(t, func() bool { return e.p.subs.Load() > subs }, 5*time.Second, 50*time.Millisecond, "subscription called")
}

func TestBackgroundNotStartedWithoutGrant(t *testing.T) {
	e := startBG(t, unlicense)
	e.quiet(t, 3*time.Second)
	assert.Zero(t, e.p.hooks.Load(), "no license hook")
	exists, _ := e.queue(t)
	assert.False(t, exists, "no ee_bg queue row")
	assert.Zero(t, leaderLocks(t, e.pool), "no leader lock")

	id := e.insert(t)
	time.Sleep(time.Second)
	assert.Equal(t, "available", e.jobState(t, id), "insert works, the queue is not served")
}

func TestBackgroundStartsOnGrant(t *testing.T) {
	e := startBG(t, unlicense)
	id := e.insert(t)
	e.set(granted)
	e.host.Apply(t.Context())
	e.running(t, id)
	assert.JSONEq(t, `{"n":1,"org_id":"00000000-0000-7000-8000-000000000001"}`, string(e.p.args.Load().(json.RawMessage)), "worker gets the inserted args")
	assert.Equal(t, int32(1), e.p.hooks.Load(), "license hook ran once")
}

func TestBackgroundStopsOnGrantLoss(t *testing.T) {
	e := startBG(t, unlicense)
	before := producers()
	e.set(granted)
	e.host.Apply(t.Context())
	e.running(t, e.insert(t))
	require.Greater(t, producers(), before, "positive control: ee_bg producer runs")

	require.Eventually(t, func() bool { return e.tickRows(t) >= 2 }, 5*time.Second, 50*time.Millisecond, "positive control: ticks enqueued")
	e.set(unlicense)
	stopped := time.Now()
	e.host.Apply(t.Context())
	assert.Eventually(t, func() bool { return !e.p.leading.Load() && leaderLocks(t, e.pool) == 0 }, 5*time.Second, 50*time.Millisecond, "leader stopped, lock freed")
	assert.Less(t, time.Since(stopped), 5*time.Second)
	_, paused := e.queue(t)
	assert.True(t, paused, "ee_bg paused for every replica")
	assert.Eventually(t, func() bool { return producers() == before }, 5*time.Second, 50*time.Millisecond, "local ee_bg producer removed")

	id, ticks := e.insert(t), e.tickRows(t)
	e.quiet(t, 3*time.Second)
	assert.Equal(t, "available", e.jobState(t, id), "job waits for a grant")
	assert.Equal(t, ticks, e.tickRows(t), "periodic job no longer enqueued")

	e.set(granted)
	e.host.Apply(t.Context())
	e.running(t, id)
	_, paused = e.queue(t)
	assert.False(t, paused, "regrant resumes ee_bg")
}

// TestExpiredKeepsBackground: an expired license still enforces, so the
// background work goes on.
func TestExpiredKeepsBackground(t *testing.T) {
	e := startBG(t, grants{sdk.FeatureSAML: {Enforce: true}})
	e.running(t, e.insert(t))
	assert.Equal(t, int32(1), e.p.hooks.Load(), "license hook ran at start")
}

func TestWorkerSnoozesWithoutGrant(t *testing.T) {
	g := unlicense
	calls := 0
	m := &module{host: &Host{cfg: Config{Grant: func(f string) (bool, bool) { return g.fn(f) }}},
		m: sdk.Module{Name: "bg", Features: []sdk.Feature{sdk.FeatureSAML}}}
	w := &moduleWorker{m: m, fn: func(context.Context, json.RawMessage) error { calls++; return nil }}
	job := &river.Job[moduleArgs]{Args: moduleArgs{raw: json.RawMessage(`{}`)}}

	g = granted
	require.NoError(t, w.Work(t.Context(), job), "positive control: granted")
	assert.Equal(t, 1, calls)

	g = unlicense
	var snooze *river.JobSnoozeError
	require.ErrorAs(t, w.Work(t.Context(), job), &snooze)
	assert.Equal(t, time.Minute, snooze.Duration)
	assert.Equal(t, 1, calls, "module code not run")
}

func TestRegistrationOnlyInInit(t *testing.T) {
	var h sdk.Host
	noop := func(context.Context, json.RawMessage) error { return nil }
	mod := sdk.Module{Name: "bg", Init: func(_ context.Context, host sdk.Host) error {
		h = host
		assert.PanicsWithValue(t, `sdk: job kind "other.x" must start with "bg."`, func() { host.Jobs().AddWorker("other.x", noop) })
		assert.PanicsWithValue(t, `sdk: job kind "bg" must start with "bg."`, func() { host.Jobs().Periodic("bg", time.Second, nil) })
		assert.PanicsWithValue(t, `sdk: periodic job "bg.x" must run at most once a second`, func() { host.Jobs().Periodic("bg.x", time.Millisecond, nil) })
		assert.PanicsWithValue(t, `sdk: invalid leader name "Main"`, func() { host.Leader("Main") })
		host.Jobs().AddWorker("bg.x", noop) // positive control
		return nil
	}}
	require.NoError(t, New(Config{Grant: unlicense.fn, Mutating: map[string]bool{}, Subscribe: func(string, string, func(context.Context, string)) {}},
		[]sdk.Module{mod}).Init(t.Context(), http.NewServeMux(), river.NewWorkers()))
	require.NotNil(t, h)

	for name, call := range map[string]func(){
		"AddWorker":       func() { h.Jobs().AddWorker("bg.y", noop) },
		"Periodic":        func() { h.Jobs().Periodic("bg.y", time.Second, nil) },
		"Leader.Run":      func() { h.Leader("main").Run(t.Context(), func(context.Context) error { return nil }) },
		"Subscribe":       func() { h.Subscribe("werbot_x", func(context.Context, string) {}) },
		"OnLicenseChange": func() { h.OnLicenseChange(func(context.Context) {}) },
	} {
		assert.PanicsWithValue(t, "sdk: "+name+" called outside Init", call, name)
	}
	err := h.Jobs().Insert(t.Context(), nil, "other.x", nil, sdk.InsertOpts{})
	assert.EqualError(t, err, `sdk: job kind "other.x" must start with "bg."`)
}
