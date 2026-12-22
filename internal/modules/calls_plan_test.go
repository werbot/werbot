package modules

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// bothLicensed is a license of dynamic_db_users and rotation.
var bothLicensed = grants{sdk.FeatureDynamicDBUsers: full, sdk.FeatureRotation: full}

// planGatewayHost is the initialized host of mods, licensed by bothLicensed,
// with plans.
func planGatewayHost(t *testing.T, pool *pgxpool.Pool, plans *limits.Plans, mods ...sdk.Module) *Host {
	t.Helper()
	h := New(Config{Pool: pool, Metrics: metrics.NewRegistry(), Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{},
		Grant: bothLicensed.fn, Plans: plans}, mods)
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	return h
}

// countingPart is the part name; it counts its builds by organization.
func countingPart(name string, built map[uuid.UUID]int) part {
	return part{name: name, build: func(_ context.Context, _ pgx.Tx, org, _ uuid.UUID) ([]byte, error) {
		built[org]++
		return []byte(name), nil
	}}
}

// TestBuildPartsFollowsPlan: a snapshot has the parts of the modules in the
// plan of its organization; the others are not built. A module without
// features and, while the plan is unknown, every licensed one are built.
func TestBuildPartsFollowsPlan(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b, unknown := uuid.New(), uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureDynamicDBUsers), b: {}})
	built := map[uuid.UUID]int{}
	h := planGatewayHost(t, pool, plans,
		partModule("dyn", countingPart("dyn", built), sdk.FeatureDynamicDBUsers),
		partModule("oss", constPart("oss", []byte("oss"))),
		partModule("rot", countingPart("rot", built), sdk.FeatureRotation))
	parts := func(org uuid.UUID) map[string][]byte {
		t.Helper()
		got, failed, err := h.BuildParts(t.Context(), org, uuid.New())
		require.NoError(t, err)
		assert.Empty(t, failed)
		return got
	}
	dyn, oss, rot := []byte("dyn"), []byte("oss"), []byte("rot")

	assert.Equal(t, map[string][]byte{"dyn": dyn, "oss": oss}, parts(a), "positive control")
	assert.Equal(t, map[string][]byte{"oss": oss}, parts(b))
	assert.Equal(t, map[uuid.UUID]int{a: 1}, built, "nothing is built for B")
	src.set(plans, b, planOf(sdk.FeatureRotation))
	assert.Equal(t, map[string][]byte{"oss": oss, "rot": rot}, parts(b), "the new plan of B")
	src.set(plans, a, sdk.Plan{Features: []sdk.Feature{sdk.FeatureDynamicDBUsers}, State: sdk.PlanFrozen})
	assert.Equal(t, map[string][]byte{"dyn": dyn, "oss": oss}, parts(a), "a frozen plan keeps the protections")

	src.err = errors.New("source down")
	assert.Equal(t, map[string][]byte{"dyn": dyn, "oss": oss, "rot": rot}, parts(unknown), "unknown plan: the license")
}

// TestBuildPartsLoadsPlanFirst: the plan is asked for before the transaction
// of the parts, so the source never waits for a connection the build holds.
func TestBuildPartsLoadsPlanFirst(t *testing.T) {
	pool, _ := dbtest.New(t)
	var asked, building []int32
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(planFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
		asked = append(asked, pool.Stat().AcquiredConns())
		return planOf(sdk.FeatureRotation), nil
	})))
	h := planGatewayHost(t, pool, plans, partModule("rot", part{name: "rot", build: func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) ([]byte, error) {
		building = append(building, pool.Stat().AcquiredConns())
		return nil, nil
	}}, sdk.FeatureRotation))
	_, _, err := h.BuildParts(t.Context(), uuid.New(), uuid.New())
	require.NoError(t, err)
	assert.Equal(t, []int32{1}, building, "positive control: the build holds a connection")
	assert.Equal(t, []int32{0}, asked)
}

// TestModuleCallFollowsPlan: a gateway may call a module that is in the plan
// of its own organization, whatever the plan of another one.
func TestModuleCallFollowsPlan(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureDynamicDBUsers), b: planOf(sdk.FeatureRotation)})
	called := map[uuid.UUID]int{}
	h := planGatewayHost(t, nil, plans, callModule(map[string]callFn{
		"dyncreds.ping": func(_ context.Context, gw sdk.GatewayCaller, _ []byte) ([]byte, error) {
			called[gw.OrgID]++
			return nil, nil
		}}))
	call := func(org uuid.UUID) error {
		_, err := h.Call(t.Context(), sdk.GatewayCaller{OrgID: org}, "dyncreds.ping", nil)
		return err
	}
	refused := func(org uuid.UUID) {
		t.Helper()
		err := call(org)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		assert.ErrorContains(t, err, "feature not licensed")
	}

	require.NoError(t, call(a), "positive control")
	refused(b)
	refused(uuid.Nil)
	assert.Equal(t, map[uuid.UUID]int{a: 1}, called, "fn not called for B")
	src.set(plans, b, planOf(sdk.FeatureDynamicDBUsers))
	src.set(plans, a, sdk.Plan{Features: []sdk.Feature{sdk.FeatureDynamicDBUsers}, State: sdk.PlanFrozen})
	require.NoError(t, call(b), "the new plan of B")
	require.NoError(t, call(a), "a frozen plan keeps the calls working")
	src.set(plans, a, sdk.Plan{})
	refused(a)
	assert.Equal(t, map[uuid.UUID]int{a: 2, b: 1}, called)
}

// TestRequireFollowsPlan: a requirement is asked while its own feature is in
// the plan of the organization of the session, and, as a protection, while
// that plan is unknown.
func TestRequireFollowsPlan(t *testing.T) {
	a, b, unknown := uuid.New(), uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureDynamicDBUsers), b: {}})
	type question struct {
		org uuid.UUID
		f   sdk.Feature
	}
	var asked []question
	req := func(f sdk.Feature, answer sdk.Requirement) requirement {
		return requirement{f: f, fn: func(q sdk.RequirementQuery) (sdk.Requirement, error) {
			asked = append(asked, question{q.OrgID, f})
			return answer, nil
		}}
	}
	h := planGatewayHost(t, nil, plans, sdk.Module{Name: "m", Features: []sdk.Feature{sdk.FeatureDynamicDBUsers, sdk.FeatureRotation},
		Init: func(_ context.Context, h sdk.Host) error {
			h.AddSessionRequirement(req(sdk.FeatureDynamicDBUsers, sdk.Requirement{Required: true}))
			h.AddSessionRequirement(req(sdk.FeatureRotation, sdk.Requirement{Admin: true}))
			return nil
		}})
	want := func(org uuid.UUID, required, admin []string, qs ...question) {
		t.Helper()
		asked = nil
		gotRequired, gotAdmin, err := h.Require(t.Context(), sdk.RequirementQuery{OrgID: org, ResourceID: uuid.New()})
		require.NoError(t, err)
		assert.Equal(t, required, gotRequired)
		assert.Equal(t, admin, gotAdmin)
		assert.Equal(t, qs, asked)
	}
	m := []string{"m"}

	want(a, m, nil, question{a, sdk.FeatureDynamicDBUsers})
	want(b, nil, nil)
	want(uuid.Nil, nil, nil)
	src.set(plans, b, planOf(sdk.FeatureRotation))
	want(b, nil, m, question{b, sdk.FeatureRotation})
	src.err = errors.New("source down")
	want(unknown, m, m, question{unknown, sdk.FeatureDynamicDBUsers}, question{unknown, sdk.FeatureRotation})
}

// TestGatewayGatesAskPlanOnce: with a cached plan the parts, the calls and the
// requirements of an organization ask no source.
func TestGatewayGatesAskPlanOnce(t *testing.T) {
	org := uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{org: planOf(sdk.FeatureDynamicDBUsers)})
	required := 0
	mod := callModule(map[string]callFn{"dyncreds.ping": func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) { return nil, nil }})
	h := planGatewayHost(t, nil, plans, mod, reqModule("req", sdk.FeatureDynamicDBUsers, requirement{f: sdk.FeatureDynamicDBUsers,
		fn: func(sdk.RequirementQuery) (sdk.Requirement, error) { required++; return sdk.Requirement{}, nil }}),
		partModule("part", constPart("part", nil), sdk.FeatureDynamicDBUsers))
	for range 3 {
		assert.Len(t, h.partModules(t.Context(), org), 1)
		_, err := h.Call(t.Context(), sdk.GatewayCaller{OrgID: org}, "dyncreds.ping", nil)
		require.NoError(t, err)
		_, _, err = h.Require(t.Context(), sdk.RequirementQuery{OrgID: org})
		require.NoError(t, err)
	}
	assert.Equal(t, 3, required)
	assert.Equal(t, 1, src.calls)
}
