package modules

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// planFunc is a plan source made of one function.
type planFunc func(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error)

func (f planFunc) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) { return f(ctx, orgID) }

// planJobs is module bg (saml) on a started River client that runs a job in
// the organization of its args, as the server does.
type planJobs struct {
	pool, sys *pgxpool.Pool
	jobs      sdk.Jobs
	grant     grants
	plans     *limits.Plans
	src       *planSource
	a, b      uuid.UUID

	mu  sync.Mutex
	ran []string // the org_id of the args of every job that ran
}

func startPlanJobs(t *testing.T, g grants) *planJobs {
	t.Helper()
	pool, _ := dbtest.New(t)
	e := &planJobs{pool: pool, sys: dbtest.SystemPool(t, pool), grant: g, a: uuid.New(), b: uuid.New()}
	e.plans, e.src = planned(t, map[uuid.UUID]sdk.Plan{e.a: planOf(sdk.FeatureSAML), e.b: planOf(sdk.FeatureLDAP)})
	mod := sdk.Module{Name: "bg", Features: []sdk.Feature{sdk.FeatureSAML}, Init: func(_ context.Context, h sdk.Host) error {
		e.jobs = h.Jobs()
		work := func(_ context.Context, raw json.RawMessage) error {
			var args struct {
				Org string `json:"org_id"`
			}
			err := json.Unmarshal(raw, &args)
			e.mu.Lock()
			defer e.mu.Unlock()
			e.ran = append(e.ran, args.Org)
			return err
		}
		e.jobs.AddWorker("bg.work", work)
		e.jobs.AddWorker("bg.tick", work)
		e.jobs.AddCleanupWorker("bg.clean", work)
		e.jobs.Periodic("bg.tick", 24*time.Hour, struct{}{})
		return nil
	}}
	logger := slog.New(slog.DiscardHandler)
	host := New(Config{Pool: pool, Logger: logger, Mutating: map[string]bool{}, Grant: g.fn, Plans: e.plans}, []sdk.Module{mod})
	workers := river.NewWorkers()
	require.NoError(t, host.Init(t.Context(), http.NewServeMux(), workers))
	client, err := jobs.NewClient(pool, workers, nil, logger, tenancy.Middleware(host.SystemJobKinds(), logger))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { cancel(); _ = client.Stop(context.Background()) })
	require.NoError(t, host.Start(ctx, client))
	return e
}

// insert enqueues bg.work of org and returns the job id.
func (e *planJobs) insert(t *testing.T, org uuid.UUID) (id int64) {
	t.Helper()
	return e.insertKind(t, "bg.work", org)
}

func (e *planJobs) insertKind(t *testing.T, kind string, org uuid.UUID) (id int64) {
	t.Helper()
	require.NoError(t, pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		if err := e.jobs.Insert(t.Context(), tx, kind, map[string]any{"org_id": org}, sdk.InsertOpts{}); err != nil {
			return err
		}
		return tx.QueryRow(t.Context(), `SELECT max(id) FROM river_job WHERE kind = $1`, kind).Scan(&id)
	}))
	return id
}

// waitState waits until job id has state and returns when it runs next.
func (e *planJobs) waitState(t *testing.T, id int64, state string) (next time.Duration) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var got string
		var at time.Time
		require.NoError(c, e.sys.QueryRow(t.Context(), `SELECT state, scheduled_at FROM river_job WHERE id = $1`, id).Scan(&got, &at))
		assert.Equal(c, state, got)
		next = time.Until(at)
	}, 15*time.Second, 50*time.Millisecond)
	return next
}

// done lists the organizations whose jobs ran.
func (e *planJobs) done() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string{}, e.ran...)
}

// TestWorkerUsesJobOrg: the plan of the organization of a job decides whether
// the job runs; a job of the installation follows the license.
func TestWorkerUsesJobOrg(t *testing.T) {
	e := startPlanJobs(t, grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full})
	require.Eventually(t, func() bool { return len(e.done()) == 1 }, 15*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{""}, e.done(), "the periodic job runs without an organization")

	e.waitState(t, e.insert(t, e.a), "completed")
	assert.Equal(t, []string{"", e.a.String()}, e.done(), "positive control: A")

	next := e.waitState(t, e.insert(t, e.b), "scheduled")
	assert.InDelta(t, time.Hour, next, float64(time.Minute), "B waits an hour")
	assert.Equal(t, []string{"", e.a.String()}, e.done(), "module code not run for B")
}

// TestWorkerGrants: a job runs while its feature is enforced, so also under a
// frozen plan and an expired license; without the license it waits a minute,
// plan or not (the queue stops with the license; a job already taken gets
// here).
func TestWorkerGrants(t *testing.T) {
	active, frozen, none := uuid.New(), uuid.New(), uuid.New()
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{
		active: planOf(sdk.FeatureSAML),
		frozen: {Features: []sdk.Feature{sdk.FeatureSAML}, State: sdk.PlanFrozen},
	})
	for _, c := range []struct {
		desc  string
		g     grants
		plans *limits.Plans
		org   uuid.UUID
		wait  time.Duration // 0: the job runs
	}{
		{"active", grants{sdk.FeatureSAML: full}, plans, active, 0},
		{"frozen plan", grants{sdk.FeatureSAML: full}, plans, frozen, 0},
		{"expired license", grants{sdk.FeatureSAML: enforced}, plans, active, 0},
		{"expired license, no source", grants{sdk.FeatureSAML: enforced}, nil, active, 0},
		{"not in the plan", grants{sdk.FeatureSAML: full}, plans, none, time.Hour},
		{"no license", grants{}, plans, active, time.Minute},
	} {
		ran := false
		h := planHost(c.g, c.plans, samlModule(&calls{}))
		w := &moduleWorker{m: h.mods[0], fn: func(context.Context, json.RawMessage) error { ran = true; return nil }}
		err := w.Work(tenancy.WithOrg(t.Context(), c.org), &river.Job[moduleArgs]{})
		assert.Equal(t, c.wait == 0, ran, c.desc)
		if c.wait == 0 {
			assert.NoError(t, err, c.desc)
			continue
		}
		snooze, ok := errors.AsType[*river.JobSnoozeError](err)
		if assert.True(t, ok, c.desc) {
			assert.Equal(t, c.wait, snooze.Duration, c.desc)
		}
	}
}

// TestCanceledCallerNotGranted: a request or a job whose context ends while
// the plan is loaded is decided by the plan all the same.
func TestCanceledCallerNotGranted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := uuid.New(), uuid.New()
		var cancel context.CancelFunc
		plans := limits.NewPlans(slog.New(slog.DiscardHandler))
		require.NoError(t, plans.SetSource(planFunc(func(_ context.Context, org uuid.UUID) (sdk.Plan, error) {
			cancel()
			time.Sleep(time.Second)
			return map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML)}[org], nil
		})))
		var c calls
		host := planHost(grants{sdk.FeatureSAML: full}, plans, samlModule(&c))
		mux := http.NewServeMux()
		require.NoError(t, host.Init(t.Context(), mux, nil))
		ran := 0
		w := &moduleWorker{m: host.mods[0], fn: func(context.Context, json.RawMessage) error { ran++; return nil }}
		giveUp := func(ctx context.Context, do func(ctx context.Context)) {
			plans.InvalidateAll()
			ctx, stop := context.WithCancel(ctx)
			defer stop()
			cancel = stop
			do(ctx)
		}
		for _, org := range []uuid.UUID{a, b} {
			var code int
			var err error
			giveUp(as(t.Context(), org, uuid.New(), principal.RoleOwner), func(ctx context.Context) {
				code = serve(ctx, mux, http.MethodPost, getProc, "application/json").Code
			})
			giveUp(tenancy.WithOrg(t.Context(), org), func(ctx context.Context) { err = w.Work(ctx, &river.Job[moduleArgs]{}) })
			if org == a {
				assert.Equal(t, http.StatusOK, code, "positive control")
				assert.NoError(t, err)
				continue
			}
			assert.Equal(t, http.StatusForbidden, code)
			assert.Error(t, err)
		}
		assert.Equal(t, 1, c.n, "handler called for A only")
		assert.Equal(t, 1, ran, "job of A only")
	})
}

// TestGrantContextEnded: the plan decides about the grant also when the
// context of the caller ends while the plan is loaded.
func TestGrantContextEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reduced, unseen, granted := uuid.New(), uuid.New(), uuid.New()
		var mu sync.Mutex
		has := map[uuid.UUID][]sdk.Feature{reduced: {sdk.FeatureSAML}, granted: {sdk.FeatureSAML}}
		plans := limits.NewPlans(slog.New(slog.DiscardHandler))
		require.NoError(t, plans.SetSource(planFunc(func(_ context.Context, org uuid.UUID) (sdk.Plan, error) {
			time.Sleep(time.Second)
			mu.Lock()
			defer mu.Unlock()
			return planOf(has[org]...), nil
		})))
		h := planHost(grants{sdk.FeatureSAML: full}, plans, samlModule(&calls{}))
		require.Equal(t, full, h.Grant(t.Context(), reduced, sdk.FeatureSAML), "positive control")
		mu.Lock()
		has[reduced] = nil
		mu.Unlock()

		for org, want := range map[uuid.UUID]sdk.Grant{reduced: {}, unseen: {}, granted: full} {
			for desc, grant := range map[string]func(context.Context) sdk.Grant{
				"feature": func(ctx context.Context) sdk.Grant { return h.Grant(ctx, org, sdk.FeatureSAML) },
				"module":  func(ctx context.Context) sdk.Grant { return h.mods[0].orgGrant(ctx, org) },
			} {
				plans.Invalidate(org)
				ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
				assert.Equal(t, want, grant(ctx), desc)
				cancel()
			}
		}
	})
}

// TestWorkerWaitsForPlan: a job kept while the plan had no feature runs once
// when its turn comes after the plan got the feature.
func TestWorkerWaitsForPlan(t *testing.T) {
	e := startPlanJobs(t, grants{sdk.FeatureSAML: full})
	id := e.insert(t, e.b)
	e.waitState(t, id, "scheduled")
	require.NotContains(t, e.done(), e.b.String())

	e.src.set(e.plans, e.b, planOf(sdk.FeatureSAML))
	_, err := e.sys.Exec(t.Context(), `UPDATE river_job SET scheduled_at = now() WHERE id = $1`, id) // the hour is over
	require.NoError(t, err)
	e.waitState(t, id, "completed")
	count := 0
	for _, org := range e.done() {
		if org == e.b.String() {
			count++
		}
	}
	assert.Equal(t, 1, count, "the same job ran once")
}
