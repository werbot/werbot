package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// planSource answers the plans of a test and counts its calls per organization.
type planSource struct {
	mu    sync.Mutex
	plans map[uuid.UUID]sdk.Plan
	calls map[uuid.UUID]int
}

func newPlanSource() *planSource {
	return &planSource{plans: map[uuid.UUID]sdk.Plan{}, calls: map[uuid.UUID]int{}}
}

func (s *planSource) Plan(_ context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[orgID]++
	return s.plans[orgID], nil
}

func (s *planSource) set(orgID uuid.UUID, p sdk.Plan) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plans[orgID] = p
}

// planRig is listenNotify with the plans of two organizations, both cached.
type planRig struct {
	pool, sys *pgxpool.Pool
	plans     *limits.Plans
	src       *planSource
	logs      *syncBuffer
	listens   atomic.Int32
	a, b      uuid.UUID
}

func startPlanRig(t *testing.T) *planRig {
	t.Helper()
	pool, _ := dbtest.New(t)
	r := &planRig{pool: pool, sys: dbtest.SystemPool(t, pool), src: newPlanSource(), logs: &syncBuffer{}, a: uuid.New(), b: uuid.New()}
	logger := slog.New(slog.NewTextHandler(r.logs, nil))
	r.plans = limits.NewPlans(logger)
	require.NoError(t, r.plans.SetSource(r.src))
	reload := func(context.Context) error { return nil }
	ctx, cancel := context.WithCancel(t.Context())
	// the license trigger is the last step of each LISTEN before the keys
	done := listenNotify(ctx, pool, tunnel.NewHub(), r.plans, reload, func() { r.listens.Add(1) }, reload, testOrgKeys(t, pool), &subscriptions{}, logger)
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool { return r.listens.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
	r.wantCalls(t, 1, 1)
	r.wantCalls(t, 1, 1) // cached
	return r
}

// wantCalls asks for both plans and expects the source to have been asked a
// and b times for them by then.
func (r *planRig) wantCalls(t *testing.T, a, b int) {
	t.Helper()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		_, _ = r.plans.Get(t.Context(), r.a)
		_, _ = r.plans.Get(t.Context(), r.b)
		r.src.mu.Lock()
		defer r.src.mu.Unlock()
		assert.Equal(c, map[uuid.UUID]int{r.a: a, r.b: b}, r.src.calls)
	}, 5*time.Second, 10*time.Millisecond)
}

func (r *planRig) notify(t *testing.T, payload string) {
	t.Helper()
	_, err := r.sys.Exec(t.Context(), "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, payload)
	require.NoError(t, err)
}

// TestPlanChangedNotify: a notification makes the server ask for the plan of
// that organization again, "*" for every plan; any other payload is logged.
func TestPlanChangedNotify(t *testing.T) {
	r := startPlanRig(t)
	r.notify(t, r.a.String())
	r.wantCalls(t, 2, 1)
	r.notify(t, "*")
	r.wantCalls(t, 3, 2)
	for i, payload := range []string{"", "x", uuid.Nil.String()} {
		r.notify(t, payload)
		require.Eventually(t, func() bool { return strings.Count(r.logs.String(), "ignoring org_plan_changed payload") == i+1 }, 5*time.Second, 5*time.Millisecond)
	}
	r.wantCalls(t, 3, 2)
	r.notify(t, r.b.String())
	r.wantCalls(t, 3, 3)
	assert.Equal(t, int32(1), r.listens.Load(), "one LISTEN all along")
}

// TestPlanChangedTellsHub: the hub gets the organization, after its plan is
// forgotten, and nothing for a payload that names none.
func TestPlanChangedTellsHub(t *testing.T) {
	a, src := uuid.New(), newPlanSource()
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(src))
	type call struct{ payload, plan string }
	var got []call
	handle := orgPlanChanged(plans, func(payload string) {
		p, _ := plans.Get(t.Context(), a)
		got = append(got, call{payload, p.Name})
	}, slog.New(slog.DiscardHandler))
	for _, name := range []string{"one", "two"} {
		_, _ = plans.Get(t.Context(), a) // caches the plan before
		src.set(a, sdk.Plan{Name: name})
		handle(map[string]string{"one": a.String(), "two": "*"}[name])
	}
	handle("x")
	assert.Equal(t, []call{{a.String(), "one"}, {"*", "two"}}, got)
}

// TestPlansInvalidatedOnReconnect: a notification may be lost while the
// LISTEN connection is down, so a reconnect forgets every plan.
func TestPlansInvalidatedOnReconnect(t *testing.T) {
	r := startPlanRig(t)
	login := dbtest.LoginPool(t, r.pool)
	_, err := login.Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND query LIKE 'LISTEN %'`)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return r.listens.Load() == 2 }, 10*time.Second, 10*time.Millisecond)
	r.wantCalls(t, 2, 2)
}

// licensePlans gives every organization the licensed ones of saml and ldap.
type licensePlans struct{ h sdk.Host }

func (p licensePlans) Plan(context.Context, uuid.UUID) (sdk.Plan, error) {
	return sdk.Plan{Features: slices.DeleteFunc([]sdk.Feature{sdk.FeatureSAML, sdk.FeatureLDAP},
		func(f sdk.Feature) bool { return !p.h.License(f).Enforce })}, nil
}

// TestPlansInvalidatedOnLicenseChange: a source may depend on the license, so
// the plans are asked for again once the new license is loaded, before the
// license hooks of the modules run.
func TestPlansInvalidatedOnLicenseChange(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := uuid.New(), uuid.New()
	var host sdk.Host
	hooked, listening := make(chan [2]sdk.Grant, 8), make(chan struct{}, 100)
	mod := sdk.Module{Name: "cloud", Features: []sdk.Feature{sdk.FeatureSAML, sdk.FeatureLDAP}, Init: func(_ context.Context, h sdk.Host) error {
		host = h
		h.AddOrgPlans(licensePlans{h})
		h.Subscribe("werbot_test_plans", func(context.Context, string) { listening <- struct{}{} })
		h.OnLicenseChange(func(ctx context.Context) {
			hooked <- [2]sdk.Grant{h.Grant(ctx, a, sdk.FeatureLDAP), h.Grant(ctx, b, sdk.FeatureLDAP)}
		})
		return nil
	}}
	storeLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))
	startServeKeys(t, config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true}, pool, []sdk.Module{mod}, fstest.MapFS{}, slog.New(slog.DiscardHandler), testLicenseKeys)
	next := func() [2]sdk.Grant {
		select {
		case g := <-hooked:
			return g
		case <-time.After(licenseWait):
			t.Fatal("no license hook")
			return [2]sdk.Grant{}
		}
	}
	require.Equal(t, [2]sdk.Grant{}, next(), "ldap is not licensed")
	// The first LISTEN forgets the plans too: cache them after it.
	sys := dbtest.SystemPool(t, pool)
	require.Eventually(t, func() bool {
		_, err := sys.Exec(t.Context(), "SELECT pg_notify('werbot_test_plans', '')")
		return err == nil && len(listening) > 0
	}, 5*time.Second, 20*time.Millisecond)
	full := sdk.Grant{Enforce: true, Configure: true}
	for _, org := range []uuid.UUID{a, b} {
		require.Equal(t, full, host.Grant(t.Context(), org, sdk.FeatureSAML), "positive control; the plan is cached")
	}

	storeLicense(t, pool, []string{"ldap"}, time.Now().AddDate(1, 0, 0))
	assert.Equal(t, [2]sdk.Grant{full, full}, next(), "the plan of the new license")
	assert.Zero(t, host.Grant(t.Context(), a, sdk.FeatureSAML))
}

// TestOptionsOrgPlans: the source of Options answers for a whole server: the
// module works for A, not for B, until the plan of B changes; a frozen plan
// of A refuses changes.
func TestOptionsOrgPlans(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b, src := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b"), newPlanSource()
	saml := []sdk.Feature{sdk.FeatureSAML}
	src.set(a.ID, sdk.Plan{Features: saml})
	inA, inB := clientIn(t, sys, a.ID, a.Owner), clientIn(t, sys, b.ID, b.Owner)
	storeLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))
	httpAddr := freeAddr(t)
	r := startRunWith(t, []string{"server"}, env(map[string]string{
		"WERBOT_DATABASE_URL": dbURL, "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": "http://" + httpAddr,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(), "WERBOT_ENV": "development",
	}), Options{LicenseKeys: testLicenseKeys, OrgPlans: src}).healthy(t)

	want := func(hc *http.Client, method string, code int, text string) {
		t.Helper()
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			got, body := compatCall(t, hc, r.api, method)
			assert.Equal(c, code, got)
			assert.Contains(c, body, text)
		}, licenseWait, 50*time.Millisecond)
	}
	change := func(org uuid.UUID, p sdk.Plan) {
		src.set(org, p)
		_, err := sys.Exec(t.Context(), "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, org.String())
		require.NoError(t, err)
	}
	want(inA, "Set", http.StatusOK, "{}")
	want(inB, "Get", http.StatusForbidden, "feature not licensed")
	change(b.ID, sdk.Plan{Features: saml})
	want(inB, "Set", http.StatusOK, "{}")
	change(a.ID, sdk.Plan{Features: saml, State: sdk.PlanFrozen})
	want(inA, "Set", http.StatusBadRequest, "organization frozen")
	want(inA, "Get", http.StatusOK, "{}")
	want(inB, "Set", http.StatusOK, "{}")
}

// TestSecondPlanSource: a module does not replace the source of Options, which
// goes on to answer; a second module with a source is refused.
func TestSecondPlanSource(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t)}
	withTestDefaults(t, &cfg)
	o := testServeOpts(t, cfg, pool)
	src, module, org := newPlanSource(), newPlanSource(), uuid.New()
	src.set(org, sdk.Plan{Features: []sdk.Feature{sdk.FeatureSAML}})
	module.set(org, sdk.Plan{Features: []sdk.Feature{sdk.FeatureLDAP}})
	o.OrgPlans, o.LicenseKeys = src, testLicenseKeys
	storeLicense(t, pool, []string{"saml", "ldap"}, time.Now().AddDate(1, 0, 0))
	errInit := errors.New("stop here")
	first := sdk.Module{Name: "cloud", Init: func(_ context.Context, h sdk.Host) error { h.AddOrgPlans(module); return nil }}
	second := sdk.Module{Name: "second", Init: func(ctx context.Context, h sdk.Host) error {
		assert.PanicsWithValue(t, "sdk: OrgPlans already registered", func() { h.AddOrgPlans(module) })
		assert.True(t, h.Grant(ctx, org, sdk.FeatureSAML).Enforce, "the plan of Options")
		assert.Zero(t, h.Grant(ctx, org, sdk.FeatureLDAP), "not that of the module")
		return errInit
	}}
	require.ErrorIs(t, serve(t.Context(), cfg, slog.New(slog.DiscardHandler), pool, []sdk.Module{first, second}, nil, o), errInit)
}

// TestLicenseGrantNoAlloc: the license half of a cached grant allocates
// nothing either (the plan half: TestGrantCachedNoAlloc of internal/modules).
func TestLicenseGrantNoAlloc(t *testing.T) {
	pool, _ := dbtest.New(t)
	storeLicense(t, pool, []string{"ldap", "saml"}, time.Now().AddDate(1, 0, 0))
	l := system.NewLicenses(system.LicenseConfig{Pool: pool, Keys: testLicenseKeys})
	require.NoError(t, l.Load(t.Context()))
	enforce, _ := l.Grant("saml")
	require.True(t, enforce)
	assert.Zero(t, testing.AllocsPerRun(100, func() { l.Grant("saml") }))
}
