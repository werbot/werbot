package modules

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// countingContext is a policy context provider of feature that counts its
// calls and fails with err.
type countingContext struct {
	feature sdk.Feature
	err     error
	calls   int
}

func (c *countingContext) Name() string         { return "risk" }
func (c *countingContext) Feature() sdk.Feature { return c.feature }

func (c *countingContext) Approval(context.Context, sdk.Approval) (map[string]any, error) {
	c.calls++
	return nil, c.err
}

// contextAdder is the Host method this stage adds to sdk.Host.
type contextAdder interface{ AddPolicyContext(sdk.PolicyContext) }

// contextModule adds pc in Init and keeps its Host in *h.
func contextModule(pc sdk.PolicyContext, h *sdk.Host, features ...sdk.Feature) sdk.Module {
	return sdk.Module{Name: "m", Features: features, Init: func(_ context.Context, host sdk.Host) error {
		*h = host
		host.(contextAdder).AddPolicyContext(pc)
		return nil
	}}
}

// TestHostPolicyContextLicense: a provider runs while its feature is
// enforced, also expired, never without a grant; its failures count by
// provider; it is added only in Init and only for a feature of its module.
func TestHostPolicyContextLicense(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, `{"resource_ids": ["`+f.ResourceID.String()+`"]}`, `{"all_users": true}`, `{}`)
	acc := access.New(pool, &dbtest.Mails{}, fixedSettings{}, access.Config{})
	reg := metrics.NewRegistry()
	pc := &countingContext{feature: sdk.FeatureAIAssistant, err: errors.New("down")}
	g := grants{}
	var h sdk.Host
	newTestHost(t, Config{Access: acc, Metrics: reg}, g, contextModule(pc, &h, sdk.FeatureAIAssistant))
	request := func() {
		t.Helper()
		_, err := acc.CreateRequest(t.Context(), f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x"})
		require.NoError(t, err)
	}

	g[sdk.FeatureAIAssistant] = sdk.Grant{Enforce: true, Configure: true}
	request()
	assert.Equal(t, 1, pc.calls, "positive control: active license")
	assert.Contains(t, scrape(t, reg), `werbot_policy_context_errors_total{provider="risk"} 1`)
	g[sdk.FeatureAIAssistant] = sdk.Grant{Enforce: true}
	request()
	assert.Equal(t, 2, pc.calls, "expired license: Enforce keeps the provider")
	g[sdk.FeatureAIAssistant] = sdk.Grant{}
	request()
	assert.Equal(t, 2, pc.calls, "no license: not called")

	assert.PanicsWithValue(t, "sdk: AddPolicyContext called outside Init", func() {
		h.(contextAdder).AddPolicyContext(&countingContext{feature: sdk.FeatureAIAssistant})
	})
}

func TestHostPolicyContextFeatureOfModule(t *testing.T) {
	cfg := Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}, Grant: grants{}.fn}
	add := func(f sdk.Feature) func() {
		return func() {
			var h sdk.Host
			cfg.Access = access.New(nil, nil, nil, access.Config{})
			_ = New(cfg, []sdk.Module{contextModule(&countingContext{feature: f}, &h, sdk.FeatureAIAssistant)}).
				Init(t.Context(), http.NewServeMux(), nil)
		}
	}
	assert.NotPanics(t, add(sdk.FeatureAIAssistant), "positive control: the module's own feature")
	assert.PanicsWithValue(t, `sdk: policy context feature "ai_assistant_x" not in module "m"`, add("ai_assistant_x"))
}
