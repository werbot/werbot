package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// hookFeatures are the features of hooksModule.
var hookFeatures = []sdk.Feature{sdk.FeatureApprovalChains, sdk.FeatureAIAssistant, sdk.FeaturePIIMasking, sdk.FeatureChatOps, sdk.FeatureSAML}

// orgRuns keeps for which organizations the hooks of hooksModule ran.
type orgRuns struct {
	approvers []uuid.UUID // whom orgRule asks

	mu  sync.Mutex
	ran map[string][]uuid.UUID
}

func (r *orgRuns) add(hook string, org uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ran[hook] = append(r.ran[hook], org)
}

// has reports whether hook ran for org.
func (r *orgRuns) has(hook string, org uuid.UUID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.ran[hook], org)
}

// orgRule approves by the first vote.
type orgRule struct{ r *orgRuns }

func (orgRule) Name() string         { return "orghook" }
func (orgRule) Feature() sdk.Feature { return sdk.FeatureApprovalChains }
func (orgRule) Snapshot(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (g orgRule) Evaluate(_ context.Context, a sdk.Approval, _ json.RawMessage, votes []sdk.Vote, _ time.Time) (sdk.Evaluation, error) {
	g.r.add("approval_rule", a.OrgID)
	if len(votes) > 0 {
		return sdk.Evaluation{Status: sdk.ApprovalApproved}, nil
	}
	return sdk.Evaluation{Status: sdk.ApprovalPending, Notify: g.r.approvers}, nil
}

func (orgRule) Eligible(context.Context, sdk.Approval, json.RawMessage, uuid.UUID) (bool, error) {
	return true, nil
}

type orgApprovalHook struct{ r *orgRuns }

func (g orgApprovalHook) OnCreate(_ context.Context, _ pgx.Tx, a sdk.Approval) error {
	g.r.add("approval_hook", a.OrgID)
	return nil
}

type orgContext struct{ r *orgRuns }

func (orgContext) Name() string         { return "orghook" }
func (orgContext) Feature() sdk.Feature { return sdk.FeatureAIAssistant }
func (g orgContext) Approval(_ context.Context, a sdk.Approval) (map[string]any, error) {
	g.r.add("policy_context", a.OrgID)
	return nil, nil
}

type orgSessionHook struct{ r *orgRuns }

func (orgSessionHook) Feature() sdk.Feature { return sdk.FeatureAIAssistant }
func (g orgSessionHook) OnEnd(_ context.Context, _ pgx.Tx, s sdk.SessionInfo) error {
	g.r.add("session_hook", s.OrgID)
	return nil
}

type orgChannel struct{ r *orgRuns }

func (orgChannel) Kind() string         { return "orghook" }
func (orgChannel) Feature() sdk.Feature { return sdk.FeatureChatOps }
func (g orgChannel) Notify(_ context.Context, n sdk.Notification) (string, error) {
	g.r.add("channel", n.OrgID)
	return "", nil
}

// hooksModule has every server hook of the core; conn is its login connector.
func hooksModule(r *orgRuns, conn sdk.AuthConnector) sdk.Module {
	return sdk.Module{Name: "orghooks", Features: hookFeatures, Init: func(_ context.Context, h sdk.Host) error {
		h.AddApprovalRule(orgRule{r})
		h.AddApprovalHook(orgApprovalHook{r})
		h.AddPolicyContext(orgContext{r})
		h.AddSessionHook(orgSessionHook{r})
		h.AddApprovalChannel(orgChannel{r})
		h.AddTextMasker(func(_ context.Context, org uuid.UUID, _ string) (string, error) {
			r.add("text_masker", org)
			return "[masked]", nil
		})
		h.AddAuthConnector(conn)
		return nil
	}}
}

// hookRig is the services of a server with hooksModule, their background
// work and LISTEN, for two organizations: the plan of A has every feature,
// the one of B none.
type hookRig struct {
	s         *services
	pool, sys *pgxpool.Pool
	src       *planSource
	runs      *orgRuns
	conn      *orgConnector
	a, b      dbtest.Fixture
}

func startHookRig(t *testing.T) *hookRig {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	pool, _ := dbtest.New(t)
	r := &hookRig{pool: pool, sys: dbtest.SystemPool(t, pool), src: newPlanSource(), runs: &orgRuns{ran: map[string][]uuid.UUID{}},
		conn: &orgConnector{idps: map[uuid.UUID]uuid.UUID{}}, a: dbtest.Seed(t, pool), b: dbtest.Seed(t, pool)}
	r.runs.approvers = []uuid.UUID{r.a.AdminID, r.b.AdminID}
	r.conn.idps[r.a.OrgID], r.conn.idps[r.b.OrgID] = uuid.New(), uuid.New()
	r.src.set(r.a.OrgID, sdk.Plan{Features: hookFeatures})
	var licensed []string
	for _, f := range hookFeatures {
		licensed = append(licensed, string(f))
	}
	storeLicense(t, pool, licensed, time.Now().AddDate(1, 0, 0))

	// as serve does
	r.s = stage4Of(t, pool, logger).d
	require.NoError(t, loadLicenses(t.Context(), config.Config{}, pool, r.s, testLicenseKeys, logger))
	require.NoError(t, r.s.Plans.SetSource(r.src))
	host, err := initModules(t.Context(), http.NewServeMux(), pool, r.s, []sdk.Module{hooksModule(r.runs, r.conn)}, &subscriptions{},
		metrics.NewRegistry(), 0, safehttp.Allow{}, logger)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	hub := tunnel.NewHub()
	licensing, err := startBackground(ctx, ctx, host, r.s, hub)
	require.NoError(t, err)
	reload := func(context.Context) error { return nil }
	listening := listenNotify(ctx, pool, hub, r.s.Plans, reload, func() {}, reload, testOrgKeys(t, pool), &subscriptions{}, logger)
	t.Cleanup(func() {
		_ = r.s.Jobs.Stop(context.WithoutCancel(ctx))
		cancel()
		<-licensing
		<-listening
	})
	for _, f := range []dbtest.Fixture{r.a, r.b} {
		f.ApprovalPolicy(t, pool, "prod", access.ModeManual, `{"resource_ids": ["`+f.ResourceID.String()+`"]}`, `{"all_users": true}`, `{}`)
	}
	return r
}

func (r *hookRig) request(t *testing.T, f dbtest.Fixture) (access.Approval, error) {
	t.Helper()
	return r.s.Access.CreateRequest(t.Context(), f.Principal(f.MemberID),
		access.CreateRequestInput{ResourceID: &f.ResourceID, Duration: time.Hour, Reason: "x"})
}

func (r *hookRig) endSession(t *testing.T, f dbtest.Fixture) {
	t.Helper()
	id := f.StartSession(t, r.pool, f.MemberID)
	require.NoError(t, r.s.Sessions.End(t.Context(), f.OrgID, f.InstanceID, id, "closed", nil, nil))
	var ended bool
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT ended_at IS NOT NULL FROM session WHERE id = $1", id).Scan(&ended))
	assert.True(t, ended, "a session ends with or without the hook")
}

// change gives f the plan p and notifies the servers.
func (r *hookRig) change(t *testing.T, f dbtest.Fixture, p sdk.Plan) {
	t.Helper()
	r.src.set(f.OrgID, p)
	_, err := r.sys.Exec(t.Context(), "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, f.OrgID.String())
	require.NoError(t, err)
}

// waitJobs waits until the notify.channel jobs of org, at least one, are worked.
func (r *hookRig) waitJobs(t *testing.T, org uuid.UUID) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var n, open int
		require.NoError(c, r.sys.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE state <> 'completed') FROM river_job
			WHERE kind = 'notify.channel' AND args->>'org_id' = $1`, org.String()).Scan(&n, &open))
		assert.Positive(c, n)
		assert.Zero(c, open)
	}, 10*time.Second, 50*time.Millisecond)
}

// TestServerHooksFollowOrgPlan: each server hook works for A and not for B;
// without them B works as on a server without the license.
func TestServerHooksFollowOrgPlan(t *testing.T) {
	r := startHookRig(t)
	pending := map[uuid.UUID]access.Approval{}
	for _, f := range []dbtest.Fixture{r.a, r.b} {
		a, err := r.request(t, f)
		require.NoError(t, err, "both organizations request access")
		require.Equal(t, access.StatusPending, a.Status)
		pending[f.OrgID] = a
		r.endSession(t, f)
		text, err := r.s.maskText(t.Context(), f.OrgID, "secret")
		require.NoError(t, err)
		assert.Equal(t, map[bool]string{true: "[masked]", false: "secret"}[f.OrgID == r.a.OrgID], text)
		r.waitJobs(t, f.OrgID)
	}
	for _, hook := range []string{"approval_hook", "policy_context", "session_hook", "text_masker", "channel"} {
		t.Run(hook, func(t *testing.T) {
			assert.True(t, r.runs.has(hook, r.a.OrgID), "positive control: A")
			assert.False(t, r.runs.has(hook, r.b.OrgID), "B")
		})
	}
	t.Run("approval_rule", func(t *testing.T) {
		_, err := r.sys.Exec(t.Context(), "UPDATE approval_policy SET rule = 'orghook'")
		require.NoError(t, err)
		a, err := r.request(t, r.a)
		require.NoError(t, err, "positive control: A")
		a, err = r.s.Access.Decide(t.Context(), r.a.Principal(r.a.AdminID), a.ID, true, "")
		require.NoError(t, err)
		assert.Equal(t, access.StatusApproved, a.Status)

		_, err = r.request(t, r.b)
		require.ErrorIs(t, err, access.ErrRuleUnavailable)
		var n int
		require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FROM approval WHERE org_id = $1", r.b.OrgID).Scan(&n))
		assert.Equal(t, 1, n, "no approval beside the one from before the rule")
		assert.False(t, r.runs.has("approval_rule", r.b.OrgID))
		_, err = r.s.Access.Decide(t.Context(), r.b.Principal(r.b.AdminID), pending[r.b.OrgID].ID, true, "")
		assert.NoError(t, err, "B still decides a request without a rule")
	})
}

// TestServerHooksFollowPlanChange: a hook works for B at most 5 s after its
// plan got the feature and stops for A when its plan loses it.
func TestServerHooksFollowPlanChange(t *testing.T) {
	r := startHookRig(t)
	masked := func(f dbtest.Fixture) func() bool {
		return func() bool {
			text, err := r.s.maskText(t.Context(), f.OrgID, "secret")
			return err == nil && text == "[masked]"
		}
	}
	require.True(t, masked(r.a)(), "control: A before")
	require.False(t, masked(r.b)(), "control: B before")

	r.change(t, r.b, sdk.Plan{Features: hookFeatures})
	require.Eventually(t, masked(r.b), 5*time.Second, 20*time.Millisecond)
	require.True(t, masked(r.a)(), "the plan of B changes nothing for A")
	r.change(t, r.a, sdk.Plan{})
	require.Eventually(t, func() bool { return !masked(r.a)() }, 5*time.Second, 20*time.Millisecond)
	for _, f := range []dbtest.Fixture{r.a, r.b} {
		_, err := r.request(t, f)
		require.NoError(t, err)
		r.endSession(t, f)
		r.waitJobs(t, f.OrgID)
	}
	for _, hook := range []string{"approval_hook", "policy_context", "session_hook", "channel"} {
		assert.True(t, r.runs.has(hook, r.b.OrgID), "%s: B", hook)
		assert.False(t, r.runs.has(hook, r.a.OrgID), "%s: A", hook)
	}
}
