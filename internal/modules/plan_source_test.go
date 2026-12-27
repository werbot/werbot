package modules

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/sdk"
)

// adds is a module that adds src as the source of plans.
func adds(src sdk.OrgPlans) sdk.Module {
	return sdk.Module{Name: "cloud", Init: func(_ context.Context, h sdk.Host) error { h.AddOrgPlans(src); return nil }}
}

// refused is a module whose source of plans is refused.
func refused(t *testing.T, src sdk.OrgPlans) sdk.Module {
	return sdk.Module{Name: "second", Init: func(_ context.Context, h sdk.Host) error {
		assert.PanicsWithValue(t, "sdk: OrgPlans already registered", func() { h.AddOrgPlans(src) })
		return nil
	}}
}

// sourceStand has two organizations with opposite plans in the source of a
// module and in that of Options.OrgPlans, which the server sets before Init.
type sourceStand struct {
	a, b            uuid.UUID
	module, options *planSource
}

func newSourceStand() sourceStand {
	a, b := uuid.New(), uuid.New()
	return sourceStand{a: a, b: b,
		module:  &planSource{plans: map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: planOf(sdk.FeatureLDAP)}},
		options: &planSource{plans: map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureLDAP), b: planOf(sdk.FeatureSAML)}}}
}

// answers checks that a host with mods answers by want alone; options is the
// source of Options.OrgPlans, nil for none.
func (s sourceStand) answers(t *testing.T, want, other *planSource, options sdk.OrgPlans, mods ...sdk.Module) {
	t.Helper()
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(options))
	h := planHost(grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full}, plans, mods...)
	require.NoError(t, h.Init(t.Context(), nil, nil))
	for _, org := range []uuid.UUID{s.a, s.b} {
		assert.Equal(t, map[sdk.Feature]sdk.Grant{want.plans[org].Features[0]: full}, h.Grants(t.Context(), org))
	}
	assert.Equal(t, 2, want.calls)
	assert.Zero(t, other.calls, "the other source is never asked")
}

// TestTestSourceWins: a module does not replace the source of
// Options.OrgPlans; without one the source of the module answers.
func TestTestSourceWins(t *testing.T) {
	t.Run("module", func(t *testing.T) {
		s := newSourceStand()
		s.answers(t, s.module, s.options, nil, adds(s.module))
	})
	t.Run("options", func(t *testing.T) {
		s := newSourceStand()
		s.answers(t, s.options, s.module, s.options, adds(s.module))
	})
}

// TestTwoModuleSourcesPanic: a second module with a source is refused, also
// beside Options.OrgPlans, and changes nothing.
func TestTwoModuleSourcesPanic(t *testing.T) {
	t.Run("module", func(t *testing.T) {
		s := newSourceStand()
		s.answers(t, s.module, s.options, nil, adds(s.module), refused(t, s.options))
	})
	t.Run("options", func(t *testing.T) {
		s := newSourceStand()
		s.answers(t, s.options, s.module, s.options, adds(s.module), refused(t, s.module))
	})
}
