package modules

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// planSource is a plan source of a test: it answers from plans (an unknown
// organization has a plan without features), or with err.
type planSource struct {
	mu    sync.Mutex
	plans map[uuid.UUID]sdk.Plan
	err   error
	calls int
}

func (s *planSource) Plan(_ context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.plans[orgID], s.err
}

// planned is a cache asking a source with plans.
func planned(t testing.TB, plans map[uuid.UUID]sdk.Plan) (*limits.Plans, *planSource) {
	t.Helper()
	src := &planSource{plans: plans}
	p := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, p.SetSource(src))
	return p, src
}

// set gives orgID the plan plan and forgets the cached one.
func (s *planSource) set(p *limits.Plans, orgID uuid.UUID, plan sdk.Plan) {
	s.mu.Lock()
	s.plans[orgID] = plan
	s.mu.Unlock()
	p.Invalidate(orgID)
}

func planHost(g grants, plans *limits.Plans, mods ...sdk.Module) *Host {
	return New(Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{setProc: true}, Grant: g.fn, Plans: plans}, mods)
}

func planOf(features ...sdk.Feature) sdk.Plan { return sdk.Plan{Features: features} }

var (
	full     = sdk.Grant{Enforce: true, Configure: true}
	enforced = sdk.Grant{Enforce: true}
)

// legacyModule is gated by the deprecated Feature "ee", which sdk.Features
// does not list.
func legacyModule(c *calls) sdk.Module {
	return sdk.Module{Name: "a", Feature: "ee", //nolint:staticcheck // the deprecated field under test
		Init: func(_ context.Context, h sdk.Host) error {
			h.Handle("/werbot.ee.v1.TestService/", c.handler())
			return nil
		}}
}

// TestGrantSelfHosted: without a source of plans the grant of an organization
// is the license, a feature outside sdk.Features included.
func TestGrantSelfHosted(t *testing.T) {
	org := uuid.New()
	for name, g := range map[string]grants{
		"none":    {},
		"valid":   {sdk.FeatureSAML: full, "ee": full},
		"expired": {sdk.FeatureSAML: enforced, "ee": enforced},
	} {
		for desc, plans := range map[string]*limits.Plans{"no cache": nil, "no source": limits.NewPlans(slog.New(slog.DiscardHandler))} {
			var c calls
			h := planHost(g, plans, legacyModule(&c))
			mux := http.NewServeMux()
			require.NoError(t, h.Init(t.Context(), mux, nil))
			m := h.mods[0]
			for _, f := range append(sdk.Features(), "ee") {
				assert.Equal(t, m.License(f), m.Grant(t.Context(), org, f), "%s, %s: %s", name, desc, f)
			}
			assert.Equal(t, m.grant(), m.orgGrant(t.Context(), org), "%s, %s: module", name, desc)
			assert.Equal(t, map[sdk.Feature]sdk.Grant(g), h.Grants(t.Context(), org), "%s, %s", name, desc)

			want := http.StatusOK
			if name == "none" {
				want = http.StatusForbidden
			}
			ctx := as(t.Context(), org, uuid.New(), principal.RoleOwner)
			assert.Equal(t, want, serve(ctx, mux, http.MethodPost, getProc, "application/json").Code, "%s, %s: the module of the deprecated feature", name, desc)
		}
	}
}

// TestGrantFollowsPlan: an organization may use a feature that both the
// license and its own plan have.
func TestGrantFollowsPlan(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML, sdk.FeatureSCIM), b: {}})
	h := planHost(grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full, "ee": full}, plans)
	grant := func(org uuid.UUID, f sdk.Feature) sdk.Grant { return h.Grant(t.Context(), org, f) }

	assert.Equal(t, full, grant(a, sdk.FeatureSAML), "license and plan")
	assert.Zero(t, grant(a, sdk.FeatureLDAP), "not in the plan")
	assert.Zero(t, grant(a, sdk.FeatureSCIM), "not in the license")
	assert.Zero(t, grant(a, "ee"), "a feature outside sdk.Features the plan does not list")
	for _, f := range []sdk.Feature{sdk.FeatureSAML, sdk.FeatureLDAP, sdk.FeatureSCIM} {
		assert.Zero(t, grant(b, f), "the plan of B is empty: %s", f)
	}
}

// TestGrantFrozen: a frozen plan protects but opens no settings; past_due and
// free do not freeze.
func TestGrantFrozen(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{b: planOf(sdk.FeatureSAML)})
	h := planHost(grants{sdk.FeatureSAML: full}, plans)
	for _, c := range []struct {
		state    sdk.PlanState
		features []sdk.Feature
		want     sdk.Grant
	}{
		{sdk.PlanActive, []sdk.Feature{sdk.FeatureSAML}, full},
		{sdk.PlanPastDue, []sdk.Feature{sdk.FeatureSAML}, full},
		{sdk.PlanFree, []sdk.Feature{sdk.FeatureSAML}, full},
		{sdk.PlanFrozen, []sdk.Feature{sdk.FeatureSAML}, enforced},
		{sdk.PlanFree, nil, sdk.Grant{}},
	} {
		src.set(plans, a, sdk.Plan{State: c.state, Features: c.features})
		assert.Equal(t, c.want, h.Grant(t.Context(), a, sdk.FeatureSAML), "%s %v", c.state, c.features)
		assert.Equal(t, full, h.Grant(t.Context(), b, sdk.FeatureSAML), "B is active")
	}

	expired := planHost(grants{sdk.FeatureSAML: enforced}, plans)
	assert.Equal(t, enforced, expired.Grant(t.Context(), b, sdk.FeatureSAML), "a plan does not thaw an expired license")
}

// TestGrantPlanUnknown: while the plan is unknown the license protects,
// nothing can be configured and the grant says so; the last known plan goes on
// and is known, also a frozen one.
func TestGrantPlanUnknown(t *testing.T) {
	a, b, frozen := uuid.New(), uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: planOf(sdk.FeatureSAML),
		frozen: {Features: []sdk.Feature{sdk.FeatureSAML}, State: sdk.PlanFrozen}})
	h := planHost(grants{sdk.FeatureSAML: full}, plans)
	require.Equal(t, full, h.Grant(t.Context(), a, sdk.FeatureSAML), "positive control")
	require.Equal(t, enforced, h.Grant(t.Context(), frozen, sdk.FeatureSAML), "positive control")
	unknown := sdk.Grant{Enforce: true, PlanUnknown: true}

	src.err = errors.New("source down")
	plans.InvalidateAll()
	assert.Equal(t, full, h.Grant(t.Context(), a, sdk.FeatureSAML), "the last known plan of A")
	assert.Equal(t, enforced, h.Grant(t.Context(), frozen, sdk.FeatureSAML), "the last known plan, frozen")
	assert.Equal(t, unknown, h.Grant(t.Context(), b, sdk.FeatureSAML), "B was never known")
	assert.Zero(t, h.Grant(t.Context(), b, sdk.FeatureLDAP), "not licensed")
	assert.Equal(t, map[sdk.Feature]sdk.Grant{sdk.FeatureSAML: unknown}, h.Grants(t.Context(), b))

	src.err = nil
	plans.InvalidateAll()
	assert.Equal(t, full, h.Grant(t.Context(), b, sdk.FeatureSAML), "the source answers again")
}

func TestGrantNilOrg(t *testing.T) {
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{uuid.Nil: planOf(sdk.FeatureSAML)})
	for desc, h := range map[string]*Host{"source": planHost(grants{sdk.FeatureSAML: full}, plans), "no source": planHost(grants{sdk.FeatureSAML: full}, nil)} {
		assert.Zero(t, h.Grant(t.Context(), uuid.Nil, sdk.FeatureSAML), desc)
		assert.Empty(t, h.Grants(t.Context(), uuid.Nil), desc)
	}
	assert.Zero(t, src.calls)
}

// TestGrants: the map has the enforced grants of the organization only.
func TestGrants(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{
		a: planOf(sdk.FeatureSAML, sdk.FeatureSCIM, "ee"),
		b: {Features: []sdk.Feature{sdk.FeatureLDAP}, State: sdk.PlanFrozen},
	})
	h := planHost(grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full, "ee": enforced}, plans, legacyModule(&calls{}))
	assert.Equal(t, map[sdk.Feature]sdk.Grant{sdk.FeatureSAML: full, "ee": enforced}, h.Grants(t.Context(), a))
	assert.Equal(t, map[sdk.Feature]sdk.Grant{sdk.FeatureLDAP: enforced}, h.Grants(t.Context(), b))
	for _, org := range []uuid.UUID{a, b} {
		all := h.Grants(t.Context(), org)
		for _, f := range sdk.Features() {
			assert.Equal(t, h.Grant(t.Context(), org, f), all[f], f)
		}
	}
}

func TestAddOrgPlans(t *testing.T) {
	var h sdk.Host
	org, src := uuid.New(), &planSource{plans: map[uuid.UUID]sdk.Plan{}}
	src.plans[org] = planOf(sdk.FeatureSAML)
	init := func(_ context.Context, host sdk.Host) error {
		h = host
		assert.PanicsWithValue(t, "sdk: nil org plans", func() { host.AddOrgPlans(nil) })
		host.AddOrgPlans(src)
		assert.PanicsWithValue(t, "sdk: OrgPlans already registered", func() { host.AddOrgPlans(&planSource{}) })
		return nil
	}
	// The module that adds the source is not licensed itself.
	newTestHost(t, Config{}, grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full},
		sdk.Module{Name: "cloud", Features: []sdk.Feature{sdk.FeatureKMS}, Init: init})
	assert.PanicsWithValue(t, "sdk: AddOrgPlans called outside Init", func() { h.AddOrgPlans(src) })
	assert.Equal(t, full, h.Grant(t.Context(), org, sdk.FeatureSAML), "the first source answers")
	assert.Zero(t, h.Grant(t.Context(), org, sdk.FeatureLDAP), "also without a grant of its module")
}

// TestHandleUsesPrincipalOrg: the plan of the caller's organization decides
// about a request, whatever the plan of another one.
func TestHandleUsesPrincipalOrg(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: planOf(sdk.FeatureLDAP)})
	var c calls
	mux := newTestHost(t, Config{Plans: plans, Mutating: map[string]bool{setProc: true}}, grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full}, samlModule(&c))
	in := func(org uuid.UUID) context.Context { return as(t.Context(), org, uuid.New(), principal.RoleOwner) }

	require.Equal(t, http.StatusOK, serve(in(a), mux, http.MethodPost, setProc, "application/json").Code, "positive control: A")
	require.Equal(t, http.StatusOK, serve(in(a), mux, http.MethodGet, "/api/ee/a/x", "").Code)
	require.Equal(t, 2, c.n)
	assertConnectError(t, serve(in(b), mux, http.MethodPost, getProc, "application/json"), http.StatusForbidden, "permission_denied", "feature not licensed")
	rec := serve(in(b), mux, http.MethodGet, "/api/ee/a/x", "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "feature not licensed\n", rec.Body.String())
	assert.Equal(t, 2, c.n, "B: handler not called")

	src.set(plans, a, sdk.Plan{Features: []sdk.Feature{sdk.FeatureSAML}, State: sdk.PlanFrozen})
	assertConnectError(t, serve(in(a), mux, http.MethodPost, setProc, "application/json"), http.StatusBadRequest, "failed_precondition", "license expired")
	assert.Equal(t, 2, c.n, "frozen: handler not called")
	assert.Equal(t, http.StatusOK, serve(in(a), mux, http.MethodPost, getProc, "application/json").Code, "frozen: reads go on")

	assert.Equal(t, http.StatusOK, serve(t.Context(), mux, http.MethodGet, "/api/ee/a/hook", "").Code, "no caller: the license decides")
	unlicensed := newTestHost(t, Config{Plans: plans}, grants{}, samlModule(&c))
	assert.Equal(t, http.StatusForbidden, serve(t.Context(), unlicensed, http.MethodGet, "/api/ee/a/hook", "").Code)
	assert.Equal(t, http.StatusForbidden, serve(in(a), unlicensed, http.MethodPost, getProc, "application/json").Code, "a plan never replaces the license")
	assert.Equal(t, 4, c.n)
}

// TestGrantCachedNoAlloc: the grant of a cached plan asks no source and
// allocates nothing; the host has no database here.
func TestGrantCachedNoAlloc(t *testing.T) {
	org := uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{org: planOf(sdk.Features()...)})
	h := planHost(grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full}, plans, sdk.Module{Name: "m", Init: noopInit, Features: []sdk.Feature{sdk.FeatureLDAP, sdk.FeatureSAML}})
	require.Equal(t, full, h.Grant(t.Context(), org, sdk.FeatureSAML))
	ctx := t.Context()
	assert.Zero(t, testing.AllocsPerRun(100, func() { h.Grant(ctx, org, sdk.FeatureSAML) }))
	assert.Zero(t, testing.AllocsPerRun(100, func() { h.mods[0].orgGrant(ctx, org) }))
	assert.Equal(t, 1, src.calls)
}

func BenchmarkGrantCached(b *testing.B) {
	org := uuid.New()
	plans, src := planned(b, map[uuid.UUID]sdk.Plan{org: planOf(sdk.Features()...)})
	h := planHost(grants{sdk.FeatureAIAssistant: full}, plans)
	ctx := b.Context()
	h.Grant(ctx, org, sdk.FeatureAIAssistant)
	b.ReportAllocs()
	for b.Loop() {
		h.Grant(ctx, org, sdk.FeatureAIAssistant)
	}
	if src.calls != 1 {
		b.Fatalf("the source was asked %d times", src.calls)
	}
}
