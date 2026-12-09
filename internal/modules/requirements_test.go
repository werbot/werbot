package modules

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// requirement is a SessionRequirement of feature f answering with fn.
type requirement struct {
	f  sdk.Feature
	fn func(q sdk.RequirementQuery) (sdk.Requirement, error)
}

func (r requirement) Feature() sdk.Feature { return r.f }

func (r requirement) Require(_ context.Context, q sdk.RequirementQuery) (sdk.Requirement, error) {
	return r.fn(q)
}

// reqModule is module name of feature f whose Init adds rs.
func reqModule(name string, f sdk.Feature, rs ...sdk.SessionRequirement) sdk.Module {
	return sdk.Module{Name: name, Features: []sdk.Feature{f}, Init: func(_ context.Context, h sdk.Host) error {
		for _, r := range rs {
			h.AddSessionRequirement(r)
		}
		return nil
	}}
}

func TestHostRequire(t *testing.T) {
	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()
	user := uuid.New()
	q := sdk.RequirementQuery{OrgID: uuid.New(), ResourceID: uuid.New(), UserID: &user, Agent: true}
	var asked []sdk.RequirementQuery
	answer := func(r sdk.Requirement) requirement {
		return requirement{f: sdk.FeatureDynamicDBUsers, fn: func(got sdk.RequirementQuery) (sdk.Requirement, error) {
			asked = append(asked, got)
			return r, nil
		}}
	}
	rotation := answer(sdk.Requirement{Required: true})
	rotation.f = sdk.FeatureRotation
	unlicensed := requirement{f: sdk.FeatureSAML, fn: func(sdk.RequirementQuery) (sdk.Requirement, error) {
		t.Error("a requirement of a feature not enforced was asked")
		return sdk.Requirement{Required: true, Admin: true}, nil
	}}
	mods := []sdk.Module{
		reqModule("b", sdk.FeatureDynamicDBUsers, answer(sdk.Requirement{Required: true, Admin: true})),
		{Name: "a", Features: []sdk.Feature{sdk.FeatureDynamicDBUsers, sdk.FeatureRotation}, Init: func(_ context.Context, h sdk.Host) error {
			h.AddSessionRequirement(answer(sdk.Requirement{Admin: true}))
			h.AddSessionRequirement(rotation)
			return nil
		}},
		reqModule("c", sdk.FeatureSAML, unlicensed),
		reqModule("d", sdk.FeatureDynamicDBUsers, answer(sdk.Requirement{})),
	}
	h := partsHost(t, nil, grants{sdk.FeatureDynamicDBUsers: {Enforce: true}, sdk.FeatureRotation: {Enforce: true}, sdk.FeatureSAML: {Configure: true}},
		reg, log, mods...)

	required, admin, err := h.Require(t.Context(), q)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, required, "modules by name, each once")
	assert.Equal(t, []string{"a", "b"}, admin)
	assert.Equal(t, []sdk.RequirementQuery{q, q, q, q}, asked)

	var none *Host
	required, admin, err = none.Require(t.Context(), q)
	require.NoError(t, err, "a server without the module host has no requirement")
	assert.Nil(t, required)
	assert.Nil(t, admin)
}

// TestRequireFailsClosed: an error or a panic of a requirement fails the
// whole answer.
func TestRequireFailsClosed(t *testing.T) {
	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()
	q := sdk.RequirementQuery{OrgID: uuid.New(), ResourceID: uuid.New()}
	ok := requirement{f: sdk.FeatureDynamicDBUsers, fn: func(sdk.RequirementQuery) (sdk.Requirement, error) {
		return sdk.Requirement{Required: true}, nil
	}}
	failing := requirement{f: sdk.FeatureDynamicDBUsers, fn: func(sdk.RequirementQuery) (sdk.Requirement, error) {
		return sdk.Requirement{}, errors.New("settings unavailable")
	}}
	panicking := requirement{f: sdk.FeatureDynamicDBUsers, fn: func(sdk.RequirementQuery) (sdk.Requirement, error) { panic("bug") }}
	g := grants{sdk.FeatureDynamicDBUsers: {Enforce: true}}

	required, _, err := partsHost(t, nil, g, reg, log, reqModule("a", sdk.FeatureDynamicDBUsers, ok)).Require(t.Context(), q)
	require.NoError(t, err, "positive control")
	assert.Equal(t, []string{"a"}, required)
	_, _, err = partsHost(t, nil, g, reg, log, reqModule("a", sdk.FeatureDynamicDBUsers, ok), reqModule("b", sdk.FeatureDynamicDBUsers, failing)).Require(t.Context(), q)
	require.ErrorContains(t, err, `module "b": settings unavailable`)
	_, _, err = partsHost(t, nil, g, reg, log, reqModule("a", sdk.FeatureDynamicDBUsers, panicking)).Require(t.Context(), q)
	require.ErrorContains(t, err, `module "a"`)
}

func TestAddSessionRequirementRules(t *testing.T) {
	r := requirement{f: sdk.FeatureRotation, fn: func(sdk.RequirementQuery) (sdk.Requirement, error) { return sdk.Requirement{}, nil }}
	var kept sdk.Host
	initWith := func(add func(h sdk.Host)) func() {
		return func() {
			partsHost(t, nil, grants{}, nil, slog.New(slog.DiscardHandler), sdk.Module{Name: "m", Features: []sdk.Feature{sdk.FeatureRotation},
				Init: func(_ context.Context, h sdk.Host) error { add(h); kept = h; return nil }})
		}
	}
	require.NotPanics(t, initWith(func(h sdk.Host) { h.AddSessionRequirement(r) }), "positive control")
	foreign := r
	foreign.f = sdk.FeatureDynamicDBUsers
	assert.PanicsWithValue(t, `sdk: session requirement feature "dynamic_db_users" not in module "m"`,
		initWith(func(h sdk.Host) { h.AddSessionRequirement(foreign) }))
	assert.PanicsWithValue(t, "sdk: AddSessionRequirement called outside Init", func() { kept.AddSessionRequirement(r) })
}
