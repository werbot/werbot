package modules

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// orgHooks is a module with the approval rule "chain", an approval hook, a
// policy context, a session hook and a text masker; each keeps the
// organizations it ran for.
type orgHooks struct{ ran map[string][]uuid.UUID }

func (h *orgHooks) saw(hook string, org uuid.UUID) { h.ran[hook] = append(h.ran[hook], org) }

type orgRule struct {
	stubRule
	h      *orgHooks
	notify []uuid.UUID
}

func (r orgRule) Evaluate(_ context.Context, a sdk.Approval, _ json.RawMessage, votes []sdk.Vote, _ time.Time) (sdk.Evaluation, error) {
	r.h.saw("rule", a.OrgID)
	if len(votes) > 0 {
		return sdk.Evaluation{Status: sdk.ApprovalApproved}, nil
	}
	return sdk.Evaluation{Status: sdk.ApprovalPending, Notify: r.notify}, nil
}

func (orgRule) Snapshot(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (orgRule) Eligible(context.Context, sdk.Approval, json.RawMessage, uuid.UUID) (bool, error) {
	return true, nil
}

type orgApprovalHook struct {
	h  *orgHooks
	to map[uuid.UUID]uuid.UUID // the approver to add, by organization
	ap func() sdk.Approvals
}

func (k orgApprovalHook) OnCreate(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
	k.h.saw("approval", a.OrgID)
	if a.Status != sdk.ApprovalPending {
		return nil
	}
	return k.ap().AddApprovers(ctx, tx, a.ID, []uuid.UUID{k.to[a.OrgID]}, "test")
}

type orgContext struct{ h *orgHooks }

func (orgContext) Name() string         { return "risk" }
func (orgContext) Feature() sdk.Feature { return sdk.FeatureAIAssistant }
func (c orgContext) Approval(_ context.Context, a sdk.Approval) (map[string]any, error) {
	c.h.saw("context", a.OrgID)
	return nil, nil
}

type orgSessionHook struct{ h *orgHooks }

func (orgSessionHook) Feature() sdk.Feature { return sdk.FeatureAIAssistant }
func (k orgSessionHook) OnEnd(_ context.Context, _ pgx.Tx, s sdk.SessionInfo) error {
	k.h.saw("session", s.OrgID)
	return nil
}

// hookRig serves the module of orgHooks over a pool of one connection, which
// the source of plans needs too: a plan asked for inside a transaction gets
// none and is counted in failed.
type hookRig struct {
	pool   *pgxpool.Pool
	acc    *access.Service
	hist   *session.Service
	host   *Host
	plans  *limits.Plans
	hooks  *orgHooks
	a, b   dbtest.Fixture // only A has the features
	loads  atomic.Int32
	failed atomic.Int32
}

// allHooks adds every hook of orgHooks.
func (r *hookRig) allHooks(h sdk.Host) {
	r.addRule(h)
	r.addApprovalHook(h)
	h.AddPolicyContext(orgContext{r.hooks})
	h.AddSessionHook(orgSessionHook{r.hooks})
	h.AddTextMasker(func(_ context.Context, org uuid.UUID, _ string) (string, error) {
		r.hooks.saw("masker", org)
		return "[masked]", nil
	})
}

func (r *hookRig) addRule(h sdk.Host) {
	h.AddApprovalRule(orgRule{stubRule{"chain", sdk.FeatureApprovalChains}, r.hooks, []uuid.UUID{r.a.AdminID, r.b.AdminID}})
}

func (r *hookRig) addApprovalHook(h sdk.Host) {
	h.AddApprovalHook(orgApprovalHook{h: r.hooks, to: map[uuid.UUID]uuid.UUID{r.a.OrgID: r.a.AdminID, r.b.OrgID: r.b.AdminID}, ap: h.Approvals})
}

// startHookRig starts a hookRig whose module has the hooks add adds.
func startHookRig(t *testing.T, add func(r *hookRig, h sdk.Host)) *hookRig {
	t.Helper()
	pool, _ := dbtest.New(t)
	r := &hookRig{pool: pool, a: dbtest.Seed(t, pool), b: dbtest.Seed(t, pool), hooks: &orgHooks{ran: map[string][]uuid.UUID{}}}
	cfg := pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	features := []sdk.Feature{sdk.FeatureApprovalChains, sdk.FeatureAIAssistant, sdk.FeaturePIIMasking}
	r.plans = limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, r.plans.SetSource(planFunc(func(ctx context.Context, org uuid.UUID) (sdk.Plan, error) {
		r.loads.Add(1)
		if _, err := one.Exec(ctx, "SELECT 1"); err != nil {
			r.failed.Add(1)
			return sdk.Plan{}, err
		}
		if org == r.a.OrgID {
			return planOf(features...), nil
		}
		return planOf(sdk.FeatureSAML), nil
	})))
	r.acc = access.New(one, &dbtest.Mails{}, fixedSettings{}, access.Config{})
	r.hist = session.New(one)
	g := grants{sdk.FeatureSAML: full}
	for _, f := range features {
		g[f] = full
	}
	mod := sdk.Module{Name: "m", Features: features, Init: func(_ context.Context, h sdk.Host) error {
		add(r, h)
		return nil
	}}
	r.host = New(Config{Pool: one, Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}, Grant: g.fn, Plans: r.plans,
		Access: r.acc, History: r.hist, Metrics: metrics.NewRegistry()}, []sdk.Module{mod})
	require.NoError(t, r.host.Init(t.Context(), http.NewServeMux(), nil))
	return r
}

// policy adds the approval policy of f, with rule "chain" when ruled.
func (r *hookRig) policy(t *testing.T, f dbtest.Fixture, ruled bool) uuid.UUID {
	t.Helper()
	id := f.ApprovalPolicy(t, r.pool, "prod", access.ModeManual, `{"resource_ids": ["`+f.ResourceID.String()+`"]}`, `{"all_users": true}`, `{}`)
	if ruled {
		_, err := dbtest.SystemPool(t, r.pool).Exec(t.Context(), "UPDATE approval_policy SET rule = 'chain' WHERE id = $1", id)
		require.NoError(t, err)
	}
	return id
}

func (r *hookRig) request(t *testing.T, f dbtest.Fixture) (access.Approval, error) {
	t.Helper()
	r.plans.InvalidateAll() // a cold plan
	return r.acc.CreateRequest(t.Context(), f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Duration: time.Hour, Reason: "x"})
}

// canDecide reports what the request list tells user about approval id.
func (r *hookRig) canDecide(t *testing.T, f dbtest.Fixture, user, id uuid.UUID) bool {
	t.Helper()
	r.plans.InvalidateAll()
	v, err := r.acc.GetRequest(t.Context(), f.Principal(user), id)
	require.NoError(t, err)
	return v.CanDecide
}
