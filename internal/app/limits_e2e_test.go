package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const agentLimitText = "plan limit reached: active_agents"

// setOrgLimits gives every organization of the database the limits n; they
// work as those of a plan, the smaller one counts.
func setOrgLimits(t *testing.T, sys *pgxpool.Pool, n int64, ls ...sdk.Limit) {
	t.Helper()
	for _, l := range ls {
		_, err := sys.Exec(t.Context(), `INSERT INTO org_limit (org_id, "limit", value, set_by) SELECT id, $1, $2, 'test' FROM organization
			ON CONFLICT (org_id, "limit") DO UPDATE SET value = excluded.value`, string(l), n)
		require.NoError(t, err)
	}
}

func countRows(t *testing.T, sys *pgxpool.Pool, query string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, sys.QueryRow(t.Context(), query, args...).Scan(&n))
	return n
}

// TestOAuthAgentsLimit: at the limit of A the consent and the token exchange
// create no agent and pass the refusal on with its exact text; agents that
// exist go on, and B is not held back.
func TestOAuthAgentsLimit(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b, src := dbtest.Seed(t, pool), dbtest.Seed(t, pool), newPlanSource()
	src.set(a.OrgID, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitActiveAgents: 2}})
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(src))
	agents := oauthAgents{agents: agentic.New(pool, &dbtest.Mails{}, agentic.Config{PlanLimits: limits.New(plans)}), logger: slog.New(slog.DiscardHandler)}
	consent := func(f dbtest.Fixture, client string) (uuid.UUID, error) {
		return agents.EnsureAgent(t.Context(), f.OrgID, f.MemberID, client)
	}
	start := func(f dbtest.Fixture, name string) (uuid.UUID, error) {
		id, _, _, err := agents.StartAgentRun(t.Context(), f.OrgID, f.MemberID, name, "claude-code", "", nil)
		return id, err
	}
	agreed, err := consent(a, "Claude")
	require.NoError(t, err, "positive control: consent")
	started, err := start(a, "ops")
	require.NoError(t, err, "positive control: exchange")

	refused, err := consent(a, "Codex")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.EqualError(t, err, agentLimitText)
	assert.Equal(t, uuid.Nil, refused)
	refused, err = start(a, "deploy")
	require.ErrorIs(t, err, sdk.ErrLimitReached)
	require.EqualError(t, err, agentLimitText)
	assert.Equal(t, uuid.Nil, refused)
	assert.Equal(t, 2, countRows(t, sys, "SELECT count(*) FROM agent WHERE org_id = $1", a.OrgID))
	assert.Equal(t, 1, countRows(t, sys, "SELECT count(*) FROM agent_run WHERE org_id = $1", a.OrgID))

	again, err := consent(a, "Claude")
	require.NoError(t, err)
	assert.Equal(t, agreed, again)
	again, err = start(a, "ops")
	require.NoError(t, err)
	assert.Equal(t, started, again)
	for _, name := range []string{"ops", "deploy", "third"} {
		_, err = start(b, name)
		require.NoError(t, err, "the limit of A is not the one of B")
	}
}

// refused asks the token endpoint for a run of agent name and expects the
// refusal with these texts.
func (r *agentRig) refused(t *testing.T, name string, code int, oauthErr, description string) {
	t.Helper()
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	got := r.post(t, "/oauth/token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token": {r.token}, "subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
		"scope": {"agent:" + name}, "audience": {oauth.Audience}, "werbot_client": {"claude-code"}}, true, &out)
	assert.Equal(t, code, got)
	assert.Equal(t, oauthErr, out.Error)
	assert.Equal(t, description, out.Description)
	assert.Empty(t, out.AccessToken)
}

// TestStartRunAgentLimit: the token endpoint of a running server answers a
// new agent over the limit with invalid_grant and the text of the refusal; an
// existing agent gets its run. A run that fails for another reason is a
// server error that does not name the reason.
func TestStartRunAgentLimit(t *testing.T) {
	r := startAgentRig(t)
	r.runToken(t, "claude") // positive control
	setOrgLimits(t, r.sys, 1, sdk.LimitActiveAgents)

	r.refused(t, "codex", http.StatusBadRequest, "invalid_grant", agentLimitText)
	assert.Equal(t, 1, countRows(t, r.sys, "SELECT count(*) FROM agent"))
	assert.Equal(t, 1, countRows(t, r.sys, "SELECT count(*) FROM agent_run"))

	require.NoError(t, r.issueCert(t, r.runToken(t, "claude")), "an existing agent over the limit")

	_, err := r.sys.Exec(t.Context(), `UPDATE agent SET limits = '{"max_rows": 100001}'`) // out of range: the start fails
	require.NoError(t, err)
	r.refused(t, "claude", http.StatusInternalServerError, "server_error", "agent run not started")
}

// TestStartRunLockedLeavesNoAgent: the token endpoint of a running server
// answers a locked sponsor's new agent as it does an existing one, and the
// refused starts take no place of the plan.
func TestStartRunLockedLeavesNoAgent(t *testing.T) {
	r := startAgentRig(t)
	r.runToken(t, "claude") // positive control
	setOrgLimits(t, r.sys, 3, sdk.LimitActiveAgents)
	_, err := r.sys.Exec(t.Context(), "INSERT INTO lock (org_id, target_type, target_id, reason) SELECT org_id, 'user', user_id, 'stop' FROM membership")
	require.NoError(t, err)
	for _, name := range []string{"claude", "one", "two", "three", "four"} {
		r.refused(t, name, http.StatusBadRequest, "invalid_grant", "agent is frozen or locked")
	}
	assert.Equal(t, 1, countRows(t, r.sys, "SELECT count(*) FROM agent"))
	assert.Equal(t, 1, countRows(t, r.sys, "SELECT count(*) FROM agent_run"))
	_, err = r.sys.Exec(t.Context(), "DELETE FROM lock")
	require.NoError(t, err)
	r.runToken(t, "one")
}

// TestExistingAccessNotCut: once the limits are below what the organization
// uses, nothing new is created, but a sign-in, an open and a new SSH session,
// and a run of an existing agent go on.
func TestExistingAccessNotCut(t *testing.T) {
	s, _, p := agentStack(t)
	s.createAgent(t, "e2e", nil)
	open := s.resourceSSH(t, "srv:22")
	setOrgLimits(t, s.sys, 0, sdk.LimitActiveHumans, sdk.LimitActiveAgents, sdk.LimitGatewayPools)

	_, err := s.agentsAPI(t).CreateAgent(t.Context(), connect.NewRequest(&werbotv1.CreateAgentRequest{Name: "new"}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "control: the limits hold")
	require.ErrorContains(t, err, agentLimitText)
	_, err = p.ExchangeAgent(t.Context(), "new", "claude-code", "")
	require.ErrorContains(t, err, agentLimitText)
	_, err = s.api.gws.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "new"}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, "plan limit reached: gateway_pools")

	signIn(t, s.url, "alice@example.com")
	sess, err := open.NewSession()
	require.NoError(t, err, "the open connection")
	out, err := sess.Output("echo hello")
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(out))
	text, code := s.exec(t, s.gwSSH, "alice+srv", "echo hello")
	assert.Zero(t, code, text)
	assert.Equal(t, "hello\n", text)
	_, _, err = s.startGateway(t, s.token)
	require.NoError(t, err, "a new instance of an existing pool")
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})
	assert.Equal(t, "Linux\n", m.exec(t, "uname").Stdout)
}

// TestLimitsSelfHostedUnlimited: the services of a server without a source of
// plans create as many agents and pools as asked.
func TestLimitsSelfHostedUnlimited(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	ctx := principal.With(t.Context(), f.Principal(f.OwnerID))
	for range 12 {
		name := "x" + uuid.NewString()[:8]
		_, err := s.d.Agents.CreateAgent(ctx, f.Principal(f.OwnerID), agentic.CreateAgentInput{Name: name})
		require.NoError(t, err)
		_, err = s.d.Agents.EnsureAgent(ctx, f.OrgID, f.MemberID, name)
		require.NoError(t, err)
		_, err = s.d.Gateways.Create(ctx, name)
		require.NoError(t, err)
	}
	setOrgLimits(t, s.sys, 1, sdk.LimitGatewayPools)
	_, err := s.d.Gateways.Create(ctx, "last")
	require.ErrorIs(t, err, sdk.ErrLimitReached, "control: the services do check limits")
}

// TestServicesFollowOrgPlan: the services of a server take the limits of
// agents and pools from the source of plans, each organization its own.
func TestServicesFollowOrgPlan(t *testing.T) {
	s, src := newStage4(t, slog.New(slog.DiscardHandler)), newPlanSource()
	require.NoError(t, s.d.Plans.SetSource(src))
	ctxA, a, userA := s.org(t, "owner")
	ctxB, b, userB := s.org(t, "owner")
	src.set(a, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitActiveAgents: 1, sdk.LimitGatewayPools: 1}})
	create := func(ctx context.Context, org, user uuid.UUID, name string) (agent, pool error) {
		_, agent = s.d.Agents.CreateAgent(ctx, principal.Principal{UserID: user, OrgID: org, Role: "owner"}, agentic.CreateAgentInput{Name: name})
		_, pool = s.d.Gateways.Create(ctx, name)
		return agent, pool
	}
	agent, pool := create(ctxA, a, userA, "one")
	require.NoError(t, errors.Join(agent, pool), "positive control")
	agent, pool = create(ctxA, a, userA, "two")
	require.EqualError(t, agent, agentLimitText)
	require.EqualError(t, pool, "plan limit reached: gateway_pools")
	for _, name := range []string{"one", "two"} {
		agent, pool = create(ctxB, b, userB, name)
		require.NoError(t, errors.Join(agent, pool), "the limits of A are not the ones of B")
	}
	for org, want := range map[uuid.UUID]int{a: 1, b: 2} {
		assert.Equal(t, want, countRows(t, s.sys, "SELECT count(*) FROM agent WHERE org_id = $1", org))
		assert.Equal(t, want, countRows(t, s.sys, "SELECT count(*) FROM gateway WHERE org_id = $1", org))
	}
}
