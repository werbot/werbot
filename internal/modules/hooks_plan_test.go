package modules

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// TestHooksByOrgPlan: every server hook runs for A, whose plan has the
// features, and not for B; without the hook B works as without a license. No
// plan is loaded while a transaction holds a connection.
func TestHooksByOrgPlan(t *testing.T) {
	r := startHookRig(t, (*hookRig).allHooks)
	a := []uuid.UUID{r.a.OrgID}
	sys := dbtest.SystemPool(t, r.pool)
	for _, f := range []dbtest.Fixture{r.a, r.b} {
		policy := r.policy(t, f, false)
		created, err := r.request(t, f)
		require.NoError(t, err)
		r.plans.InvalidateAll()
		got, err := r.acc.Approvals().Get(tenancy.WithOrg(t.Context(), f.OrgID), created.ID)
		require.NoError(t, err)
		assert.Equal(t, f.OrgID == r.a.OrgID, got.ResourceLabels != nil, "the facts come with a provider")

		text, err := r.host.MaskText(t.Context(), f.OrgID, "secret")
		require.NoError(t, err)
		assert.Equal(t, f.OrgID == r.a.OrgID, text == "[masked]")

		r.plans.InvalidateAll()
		require.NoError(t, r.hist.End(t.Context(), f.OrgID, f.InstanceID, f.StartSession(t, r.pool, f.MemberID), "closed", nil, nil))

		r.plans.InvalidateAll()
		_, err = r.acc.RequestCommandApproval(t.Context(), access.CommandApprovalInput{OrgID: f.OrgID, UserID: f.MemberID, ResourceID: f.ResourceID,
			InstanceID: f.InstanceID, Command: "ls"})
		require.NoError(t, err)
		_, err = sys.Exec(t.Context(), "UPDATE approval_policy SET break_glass = true WHERE id = $1", policy)
		require.NoError(t, err)
		r.plans.InvalidateAll()
		glass, err := r.acc.CreateRequest(t.Context(), f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x", BreakGlass: true})
		require.NoError(t, err)
		require.Equal(t, access.StatusApproved, glass.Status)
		_, err = sys.Exec(t.Context(), "UPDATE approval_policy SET mode = 'auto' WHERE id = $1", policy)
		require.NoError(t, err)
		auto, err := r.request(t, f)
		require.NoError(t, err)
		require.Equal(t, access.StatusApproved, auto.Status)
	}
	four := slices.Repeat(a, 4) // the request, the command, break-glass and auto
	assert.Equal(t, map[string][]uuid.UUID{"approval": four, "context": four, "masker": a, "session": a}, r.hooks.ran)
	assert.Positive(t, r.loads.Load(), "control: the plans were cold")
	assert.Zero(t, r.failed.Load(), "a plan was loaded inside a transaction")
}

// TestRuleByOrgPlan: a policy with a rule works for A, from the request to
// the vote; for B the rule is unavailable: nothing is created, an approval
// from before is not approved by it, a manager still denies it.
func TestRuleByOrgPlan(t *testing.T) {
	r := startHookRig(t, (*hookRig).allHooks)
	sys := dbtest.SystemPool(t, r.pool)
	r.policy(t, r.a, true)
	r.policy(t, r.b, true)
	created, err := r.request(t, r.a)
	require.NoError(t, err)
	assert.True(t, r.canDecide(t, r.a, r.a.OwnerID, created.ID), "the rule finds the owner eligible")
	assert.False(t, r.canDecide(t, r.a, r.a.MemberID, created.ID), "never the requester")
	r.plans.InvalidateAll()
	done, err := r.acc.Decide(t.Context(), r.a.Principal(r.a.AdminID), created.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, done.Status)
	assert.Equal(t, []uuid.UUID{r.a.OrgID, r.a.OrgID}, r.hooks.ran["rule"], "the request and the vote")

	_, err = r.request(t, r.b)
	require.ErrorIs(t, err, access.ErrRuleUnavailable)
	var rows int
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM approval WHERE org_id = $1", r.b.OrgID).Scan(&rows))
	assert.Zero(t, rows)
	var old uuid.UUID
	require.NoError(t, sys.QueryRow(t.Context(), `INSERT INTO approval (org_id, kind, requester_user_id, resource_id, duration, status, expires_at, rule, rule_snapshot)
		VALUES ($1, 'access', $2, $3, interval '1 hour', 'pending', now() + interval '1 hour', 'chain', '{}') RETURNING id`,
		r.b.OrgID, r.b.MemberID, r.b.ResourceID).Scan(&old))
	assert.False(t, r.canDecide(t, r.b, r.b.OwnerID, old), "nobody decides under a rule that is not available")
	r.plans.InvalidateAll()
	_, err = r.acc.Decide(t.Context(), r.b.Principal(r.b.AdminID), old, true, "")
	require.ErrorIs(t, err, access.ErrRuleUnavailable)
	r.plans.InvalidateAll()
	done, err = r.acc.Decide(t.Context(), r.b.Principal(r.b.AdminID), old, false, "")
	require.NoError(t, err)
	assert.Equal(t, access.StatusDenied, done.Status)
	assert.NotContains(t, r.hooks.ran["rule"], r.b.OrgID)
	assert.Zero(t, r.failed.Load(), "a plan was loaded inside a transaction")
}

// TestOneGateWarmsPlan: a module with a rule alone or a hook alone still has
// the plan loaded before the transaction that asks its gate.
func TestOneGateWarmsPlan(t *testing.T) {
	for name, add := range map[string]func(*hookRig, sdk.Host){"rule": (*hookRig).addRule, "approval": (*hookRig).addApprovalHook} {
		t.Run(name, func(t *testing.T) {
			r := startHookRig(t, add)
			for _, f := range []dbtest.Fixture{r.a, r.b} {
				r.policy(t, f, name == "rule")
				_, err := r.request(t, f)
				assert.Equal(t, name == "rule" && f.OrgID == r.b.OrgID, errors.Is(err, access.ErrRuleUnavailable), "%v", err)
			}
			assert.Equal(t, map[string][]uuid.UUID{name: {r.a.OrgID}}, r.hooks.ran)
			assert.Positive(t, r.loads.Load(), "control: the plans were cold")
			assert.Zero(t, r.failed.Load(), "a plan was loaded inside a transaction")
		})
	}
}

// TestHooksPlanUnknown: while the source fails the hooks of an organization
// without a known plan run, as the license says.
func TestHooksPlanUnknown(t *testing.T) {
	src := &planSource{plans: map[uuid.UUID]sdk.Plan{}, err: assert.AnError}
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(src))
	acc := access.New(nil, nil, nil, access.Config{})
	var h sdk.Host
	newTestHost(t, Config{Access: acc, Plans: plans}, grants{sdk.FeatureApprovalChains: full},
		approvalModule(stubRule{"chain", sdk.FeatureApprovalChains}, &stubHook{}, &h, sdk.FeatureApprovalChains))
	org := uuid.New()
	_, ok := acc.Rule(t.Context(), org, "chain")
	assert.True(t, ok, "unknown plan: the rule runs")
	assert.Len(t, acc.ActiveHooks(t.Context(), org), 1)
	_, ok = acc.Rule(t.Context(), uuid.Nil, "chain")
	assert.False(t, ok, "no organization, no grant")

	src.mu.Lock()
	src.err = nil
	src.mu.Unlock()
	src.set(plans, org, sdk.Plan{})
	_, ok = acc.Rule(t.Context(), org, "chain")
	assert.False(t, ok, "known plan without the feature")
	assert.Empty(t, acc.ActiveHooks(t.Context(), org))
}

// TestNotifyChannelByOrgPlan: the worker sends for A and drops the job of B.
// The plan of the moment the job is worked decides, not the one of the moment
// it was queued.
func TestNotifyChannelByOrgPlan(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureChatOps), b: planOf(sdk.FeatureOnCall)})
	ch := &fakeChannel{stubChannel: stubChannel{"slack", sdk.FeatureChatOps}, got: make(chan sdk.Notification, 8)}
	mod := channelModule("m", nil, ch)
	mod.Features = append(mod.Features, sdk.FeatureOnCall) // B has the module, not the feature of the channel
	pool, _ := dbtest.New(t)                               // the worker asks whether the organization is blocked
	host := New(Config{Pool: pool, Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}, Plans: plans, Metrics: metrics.NewRegistry(),
		Grant: grants{sdk.FeatureChatOps: full, sdk.FeatureOnCall: full}.fn, Access: access.New(nil, nil, nil, access.Config{})}, []sdk.Module{mod})
	require.NoError(t, host.Init(t.Context(), http.NewServeMux(), river.NewWorkers()))
	work := func(org uuid.UUID) (sent []uuid.UUID) {
		job := &river.Job[NotifyChannelArgs]{JobRow: &rivertype.JobRow{}, Args: NotifyChannelArgs{Org: org, Channel: "slack", N: sdk.Notification{OrgID: org}}}
		require.NoError(t, (&channelWorker{h: host}).Work(t.Context(), job))
		for len(ch.got) > 0 {
			sent = append(sent, (<-ch.got).OrgID)
		}
		return sent
	}
	assert.Equal(t, []uuid.UUID{a}, work(a), "positive control: A")
	assert.Empty(t, work(b))
	src.set(plans, a, planOf(sdk.FeatureOnCall))
	src.set(plans, b, planOf(sdk.FeatureChatOps))
	assert.Empty(t, work(a), "taken away after the job was queued")
	assert.Equal(t, []uuid.UUID{b}, work(b), "given back before the job is worked")
}

// TestEnqueueChannelsAsksNoPlan: queueing runs in the caller's transaction,
// so it never asks the source of plans.
func TestEnqueueChannelsAsksNoPlan(t *testing.T) {
	e := startChannels(t, chatops)
	var asked atomic.Int32
	require.NoError(t, e.host.cfg.Plans.SetSource(planFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
		asked.Add(1)
		return sdk.Plan{}, nil
	})))
	require.NoError(t, pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		require.NoError(t, e.host.EnqueueChannels(t.Context(), tx, e.notification()))
		assert.Zero(t, asked.Load())
		var n int
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT count(*) FROM river_job WHERE kind = 'notify.channel'").Scan(&n))
		assert.Equal(t, 1, n)
		return nil
	}))
	e.counted(t, "dropped")
	assert.Empty(t, e.ch.got, "the worker asked the plan and sent nothing")
	assert.Positive(t, asked.Load())
}
