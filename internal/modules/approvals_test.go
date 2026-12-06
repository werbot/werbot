package modules

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// stubRule is an approval rule of feature that decides nothing.
type stubRule struct {
	name    string
	feature sdk.Feature
}

func (r stubRule) Name() string         { return r.name }
func (r stubRule) Feature() sdk.Feature { return r.feature }

func (stubRule) Snapshot(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) (json.RawMessage, error) {
	return nil, nil
}

func (stubRule) Evaluate(context.Context, sdk.Approval, json.RawMessage, []sdk.Vote, time.Time) (sdk.Evaluation, error) {
	return sdk.Evaluation{}, nil
}

func (stubRule) Eligible(context.Context, sdk.Approval, json.RawMessage, uuid.UUID) (bool, error) {
	return false, nil
}

// stubHook does nothing on creation.
type stubHook struct{}

func (*stubHook) OnCreate(context.Context, pgx.Tx, sdk.Approval) error { return nil }

// approvalModule adds r and hk in Init and keeps its Host in *h.
func approvalModule(r sdk.ApprovalRule, hk sdk.ApprovalHook, h *sdk.Host, features ...sdk.Feature) sdk.Module {
	return sdk.Module{Name: "m", Features: features, Init: func(_ context.Context, host sdk.Host) error {
		*h = host
		host.AddApprovalRule(r)
		host.AddApprovalHook(hk)
		return nil
	}}
}

// TestHostApprovalRuleLicense: a rule is available while its own feature is
// enforced, a hook runs while the module is granted; both are added only in
// Init, a rule only for a feature of its module.
func TestHostApprovalRuleLicense(t *testing.T) {
	acc := access.New(nil, nil, nil, access.Config{})
	g := grants{}
	var h sdk.Host
	newTestHost(t, Config{Access: acc}, g, approvalModule(stubRule{"chain", sdk.FeatureApprovalChains}, &stubHook{}, &h,
		sdk.FeatureApprovalChains, sdk.FeatureOnCall))
	state := func() (rule bool, hooks int) {
		_, rule = acc.Rule("chain")
		return rule, len(acc.ActiveHooks())
	}

	g[sdk.FeatureApprovalChains] = sdk.Grant{Enforce: true, Configure: true}
	rule, hooks := state()
	assert.True(t, rule, "positive control: active license")
	assert.Equal(t, 1, hooks)
	g[sdk.FeatureApprovalChains] = sdk.Grant{Enforce: true}
	rule, hooks = state()
	assert.True(t, rule, "expired license: Enforce without Configure keeps the rule")
	assert.Equal(t, 1, hooks)
	g[sdk.FeatureApprovalChains] = sdk.Grant{}
	g[sdk.FeatureOnCall] = sdk.Grant{Enforce: true}
	rule, hooks = state()
	assert.False(t, rule, "the rule follows its own feature, not the module grant")
	assert.Equal(t, 1, hooks, "the hook follows the module grant")
	g[sdk.FeatureOnCall] = sdk.Grant{}
	rule, hooks = state()
	assert.False(t, rule, "no license")
	assert.Zero(t, hooks)

	assert.PanicsWithValue(t, "sdk: AddApprovalRule called outside Init", func() {
		h.AddApprovalRule(stubRule{"late", sdk.FeatureApprovalChains})
	})
	assert.PanicsWithValue(t, "sdk: AddApprovalHook called outside Init", func() { h.AddApprovalHook(&stubHook{}) })
	_, ok := acc.Rule("late")
	assert.False(t, ok)
}

func TestHostApprovalRuleFeatureOfModule(t *testing.T) {
	cfg := Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}, Grant: grants{}.fn}
	add := func(f sdk.Feature) func() {
		return func() {
			var h sdk.Host
			cfg.Access = access.New(nil, nil, nil, access.Config{})
			_ = New(cfg, []sdk.Module{approvalModule(stubRule{"chain", f}, &stubHook{}, &h, sdk.FeatureApprovalChains)}).
				Init(t.Context(), http.NewServeMux(), nil)
		}
	}
	assert.NotPanics(t, add(sdk.FeatureApprovalChains), "positive control: the module's own feature")
	assert.PanicsWithValue(t, `sdk: approval rule feature "oncall" not in module "m"`, add(sdk.FeatureOnCall))
}

// TestHostApprovals: Host.Approvals is the access service of the core.
func TestHostApprovals(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	var h sdk.Host
	newTestHost(t, Config{Access: access.New(pool, nil, nil, access.Config{})}, grants{},
		sdk.Module{Name: "m", Init: func(_ context.Context, host sdk.Host) error { h = host; return nil }})
	_, err := h.Approvals().Get(t.Context(), uuid.New())
	require.ErrorIs(t, err, sdk.ErrNotFound)
	var got []uuid.UUID
	require.NoError(t, dbx.InOrg(t.Context(), pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		got, err = h.Approvals().ResolveSubjects(t.Context(), tx, f.OrgID, sdk.Subjects{Users: []uuid.UUID{f.OwnerID}})
		return err
	}))
	assert.Equal(t, []uuid.UUID{f.OwnerID}, got)
}
