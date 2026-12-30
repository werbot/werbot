package modules

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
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
	g, org := grants{}, uuid.New()
	var h sdk.Host
	newTestHost(t, Config{Access: acc}, g, approvalModule(stubRule{"chain", sdk.FeatureApprovalChains}, &stubHook{}, &h,
		sdk.FeatureApprovalChains, sdk.FeatureOnCall))
	state := func() (rule bool, hooks int) {
		_, rule = acc.Rule(t.Context(), org, "chain")
		return rule, len(acc.ActiveHooks(t.Context(), org))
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
	_, ok := acc.Rule(t.Context(), org, "late")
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
	_, err := h.Approvals().Get(h.WithOrg(t.Context(), f.OrgID), uuid.New())
	require.ErrorIs(t, err, sdk.ErrNotFound)
	var got []uuid.UUID
	require.NoError(t, dbx.InOrg(t.Context(), pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		got, err = h.Approvals().ResolveSubjects(t.Context(), tx, f.OrgID, sdk.Subjects{Users: []uuid.UUID{f.OwnerID}})
		return err
	}))
	assert.Equal(t, []uuid.UUID{f.OwnerID}, got)
}

// stubChannel is an approval channel of feature that delivers nothing.
type stubChannel struct {
	kind    string
	feature sdk.Feature
}

func (c stubChannel) Kind() string         { return c.kind }
func (c stubChannel) Feature() sdk.Feature { return c.feature }

func (stubChannel) Notify(context.Context, sdk.Notification) (string, error) { return "", nil }

// channelModule is module name of feature chatops that adds chs in Init and
// keeps its Host in *h when h is not nil.
func channelModule(name string, h *sdk.Host, chs ...sdk.ApprovalChannel) sdk.Module {
	return sdk.Module{Name: name, Features: []sdk.Feature{sdk.FeatureChatOps}, Init: func(_ context.Context, host sdk.Host) error {
		if h != nil {
			*h = host
		}
		for _, ch := range chs {
			host.AddApprovalChannel(ch)
		}
		return nil
	}}
}

func TestAddApprovalChannel(t *testing.T) {
	add := func(chs ...sdk.ApprovalChannel) func() {
		return func() {
			newTestHost(t, Config{Access: access.New(nil, nil, nil, access.Config{})}, grants{}, channelModule("m", nil, chs...))
		}
	}
	slack := stubChannel{"slack", sdk.FeatureChatOps}
	assert.NotPanics(t, add(slack, stubChannel{"teams", sdk.FeatureChatOps}), "positive control")
	assert.PanicsWithValue(t, `sdk: duplicate approval channel "slack"`, add(slack, slack))
	for _, kind := range []string{"", "UI", "ui", "oncall", "a_b", strings.Repeat("a", 17)} {
		assert.PanicsWithValue(t, `sdk: invalid approval channel "`+kind+`"`, add(stubChannel{kind, sdk.FeatureChatOps}), kind)
	}
	assert.PanicsWithValue(t, `sdk: approval channel feature "oncall" not in module "m"`, add(stubChannel{"slack", sdk.FeatureOnCall}))

	var h sdk.Host
	newTestHost(t, Config{Access: access.New(nil, nil, nil, access.Config{})}, grants{}, channelModule("m", &h))
	assert.PanicsWithValue(t, "sdk: AddApprovalChannel called outside Init", func() { h.AddApprovalChannel(slack) })
}

// TestChannelModuleQueue: a module with a channel and no worker of its own
// gets its queue ee_<name> served while granted.
func TestChannelModuleQueue(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	logger := slog.New(slog.DiscardHandler)
	var g atomic.Pointer[grants]
	g.Store(&grants{})
	cfg := Config{Pool: pool, Logger: logger, Mutating: map[string]bool{}, Access: access.New(pool, nil, nil, access.Config{}),
		Grant: func(f string) (bool, bool) { return g.Load().fn(f) }, Subscribe: func(string, string, func(context.Context, string)) {}}
	worker := sdk.Module{Name: "w", Init: func(_ context.Context, h sdk.Host) error { // River starts only with a worker
		h.Jobs().AddWorker("w.x", func(context.Context, json.RawMessage) error { return nil })
		return nil
	}}
	host := New(cfg, []sdk.Module{channelModule("ch", nil, stubChannel{"slack", sdk.FeatureChatOps}), worker})
	workers := river.NewWorkers()
	require.NoError(t, host.Init(t.Context(), http.NewServeMux(), workers))
	client, err := jobs.NewClient(pool, workers, nil, logger)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, client.Start(context.WithoutCancel(ctx)))
	t.Cleanup(func() { cancel(); _ = client.Stop(context.Background()) })
	require.NoError(t, host.Start(ctx, client))
	queue := func(name string) (n int) {
		require.NoError(t, sys.QueryRow(t.Context(), `SELECT count(*) FROM river_queue WHERE name = $1 AND paused_at IS NULL`, name).Scan(&n))
		return n
	}

	assert.Equal(t, 1, queue("ee_w"), "positive control: the queue of a granted module with a worker")
	assert.Zero(t, queue("ee_ch"), "not granted: no queue")
	g.Store(&grants{sdk.FeatureChatOps: {Enforce: true, Configure: true}})
	host.Apply(ctx)
	assert.Equal(t, 1, queue("ee_ch"), "granted: the channel module's queue is served")
}

// fixedSettings are the access settings of migration 00124.
type fixedSettings struct{}

func (fixedSettings) AccessSettings(context.Context, uuid.UUID) (access.Settings, error) {
	return access.Settings{GrantDefaultTTL: 8 * time.Hour, GrantMaxTTL: 14 * 24 * time.Hour, RequestPendingTTL: time.Hour,
		CommandApprovalTTL: 5 * time.Minute}, nil
}

// TestHostChannelGatesChatVotes: a module's channel kind makes
// Host.Approvals().Decide check chat approval, granted or not.
func TestHostChannelGatesChatVotes(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	acc := access.New(pool, &dbtest.Mails{}, fixedSettings{}, access.Config{})
	var h sdk.Host
	newTestHost(t, Config{Access: acc}, grants{}, channelModule("m", &h, stubChannel{"slack", sdk.FeatureChatOps}))
	pol := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, `{"resource_ids": ["`+f.ResourceID.String()+`"]}`, `{"all_users": true}`, `{}`)
	a, err := acc.CreateRequest(t.Context(), f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID,
		Duration: time.Hour, Reason: "x"})
	require.NoError(t, err)

	err = h.Approvals().Decide(h.WithOrg(t.Context(), f.OrgID), a.ID, f.AdminID, sdk.VoteApprove, "", "slack")
	require.ErrorIs(t, err, sdk.ErrNotEligible)
	assert.ErrorContains(t, err, "chat approval is disabled by policy")
	_, err = sys.Exec(t.Context(), "UPDATE approval_policy SET chat_approve = true WHERE id = $1", pol)
	require.NoError(t, err)
	require.NoError(t, h.Approvals().Decide(h.WithOrg(t.Context(), f.OrgID), a.ID, f.AdminID, sdk.VoteApprove, "", "slack"), "positive control: chat approval on")
}
