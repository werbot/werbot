package access_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// testContext is a policy context provider whose answer a test programs.
type testContext struct {
	name  string
	attrs map[string]any
	err   error
	panic bool
	mu    sync.Mutex
	got   []sdk.Approval // the approvals it was called with
}

func (c *testContext) Name() string         { return c.name }
func (c *testContext) Feature() sdk.Feature { return sdk.FeatureAIAssistant }

func (c *testContext) Approval(_ context.Context, a sdk.Approval) (map[string]any, error) {
	c.mu.Lock()
	c.got = append(c.got, a)
	c.mu.Unlock()
	if c.panic {
		panic("provider bug")
	}
	return c.attrs, c.err
}

// calls are the approvals c was called with.
func (c *testContext) calls() []sdk.Approval {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]sdk.Approval(nil), c.got...)
}

// fakeEval stands for policy.EvalApprovalCondition, which this domain may
// not import: "true", "false" and "context.risk < N".
func fakeEval(cond string, attrs map[string]any) bool {
	switch cond {
	case "true":
		return true
	case "false":
		return false
	}
	var limit int64
	if _, err := fmt.Sscanf(cond, "context.risk < %d", &limit); err != nil {
		return false
	}
	risk, ok := attrs["risk"].(int64)
	return ok && risk < limit
}

// ctxEnv is a Service with fakeEval and the providers of a test.
type ctxEnv struct {
	svc      *access.Service
	pool     *pgxpool.Pool
	f        dbtest.Fixture
	q        *dbtest.Mails
	mu       sync.Mutex
	failures map[string]int // failed calls by provider
}

// newCtxEnv registers pcs, active, on a Service with fakeEval.
func newCtxEnv(t *testing.T, pcs ...*testContext) *ctxEnv {
	t.Helper()
	_, pool, f, q, set := newTestService(t)
	e := &ctxEnv{svc: access.New(pool, q, set, access.Config{WebURL: "https://werbot.test", EvalCondition: fakeEval}),
		pool: pool, f: f, q: q, failures: map[string]int{}}
	for _, pc := range pcs {
		e.svc.AddPolicyContext(pc, func() bool { return true }, func() { e.mu.Lock(); e.failures[pc.name]++; e.mu.Unlock() })
	}
	return e
}

// policy adds a policy on resource; a non-empty cond sets its auto condition.
func (e *ctxEnv) policy(t *testing.T, name, mode string, resource uuid.UUID, cond string) uuid.UUID {
	t.Helper()
	id := e.f.ApprovalPolicy(t, e.pool, name, mode, onResource(resource), allUsers, noOne)
	if cond != "" {
		_, err := e.pool.Exec(bg, "UPDATE approval_policy SET auto_condition = $1 WHERE id = $2", cond, id)
		require.NoError(t, err)
	}
	return id
}

// request is an access request of the member to resource.
func (e *ctxEnv) request(t *testing.T, resource uuid.UUID) access.Approval {
	t.Helper()
	a, err := e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &resource, Reason: "deploy"})
	require.NoError(t, err)
	return a
}

// storedRisk is the risk column of approval id.
func (e *ctxEnv) storedRisk(t *testing.T, id uuid.UUID) (risk *int) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, "SELECT risk FROM approval WHERE id = $1", id).Scan(&risk))
	return risk
}

// createAudit is the data of the access.request.create audit row of id.
func (e *ctxEnv) createAudit(t *testing.T, id uuid.UUID) (data map[string]any) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, `SELECT data FROM audit_event WHERE action = 'access.request.create' AND target_id = $1`,
		id.String()).Scan(&data))
	return data
}

// TestPolicyContextRisk: the provider sees the approval as it is stored;
// its risk goes into the row through the INSERT and into the audit.
func TestPolicyContextRisk(t *testing.T) {
	pc := &testContext{name: "risk", attrs: map[string]any{"risk": 42}}
	e := newCtxEnv(t, pc)
	e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "")
	a := e.request(t, e.f.ResourceID)
	assert.Equal(t, access.StatusPending, a.Status)
	assert.Equal(t, new(42), a.Risk)
	assert.Equal(t, new(42), e.storedRisk(t, a.ID), "written by the INSERT")
	assert.InDelta(t, 42, e.createAudit(t, a.ID)["risk"], 0)
	var created time.Time
	require.NoError(t, e.pool.QueryRow(bg, "SELECT created_at FROM approval WHERE id = $1", a.ID).Scan(&created))
	got := pc.calls()
	require.Len(t, got, 1)
	assert.Equal(t, a.ID, got[0].ID)
	assert.Equal(t, "access", got[0].Kind)
	assert.True(t, created.Equal(got[0].CreatedAt), "created_at %s, provider saw %s", created, got[0].CreatedAt)
	assert.Equal(t, e.f.MemberID, got[0].RequesterUserID)
}

// TestAutoConditionTrue: a condition that holds approves at once like an
// auto policy, and the audit names the policy.
func TestAutoConditionTrue(t *testing.T) {
	e := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 10}})
	p := e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "context.risk < 30")
	a := e.request(t, e.f.ResourceID)
	assert.Equal(t, access.StatusApproved, a.Status)
	assert.Nil(t, a.DecidedBy)
	assert.Len(t, grants(t, e.pool, a.ID), 1)
	assert.Equal(t, []any{p.String()}, e.createAudit(t, a.ID)["auto_condition_policy_ids"])
	assert.Equal(t, []string{"access.request.create", "access.request.approve", "access.grant.create"}, dbtest.AuditActions(t, e.pool))
	assert.Empty(t, e.q.Sent(), "no mail to approvers")
}

// TestAutoConditionFalse: a condition that does not hold leaves it pending.
func TestAutoConditionFalse(t *testing.T) {
	e := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 50}})
	e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "context.risk < 30")
	a := e.request(t, e.f.ResourceID)
	assert.Equal(t, access.StatusPending, a.Status)
	assert.Equal(t, new(50), e.storedRisk(t, a.ID))
	assert.Empty(t, grants(t, e.pool, a.ID))
	assert.NotContains(t, e.createAudit(t, a.ID), "auto_condition_policy_ids")
}

// TestAutoConditionWithoutModuleIsFalse: no provider, or one without the
// attribute, leaves the risk unset and the request pending.
func TestAutoConditionWithoutModuleIsFalse(t *testing.T) {
	control := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 10}})
	control.policy(t, "prod", access.ModeManual, control.f.ResourceID, "context.risk < 30")
	assert.Equal(t, access.StatusApproved, control.request(t, control.f.ResourceID).Status, "control")

	for name, pcs := range map[string][]*testContext{"no provider": nil, "no attribute": {{name: "risk", attrs: map[string]any{}}}} {
		e := newCtxEnv(t, pcs...)
		e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "context.risk < 30")
		a := e.request(t, e.f.ResourceID)
		assert.Equal(t, access.StatusPending, a.Status, name)
		assert.Nil(t, e.storedRisk(t, a.ID), name)
		assert.NotContains(t, e.createAudit(t, a.ID), "risk", name)
	}
}

// TestAutoConditionNeedsAllPolicies: every matching policy must approve by
// itself, auto or by a condition that holds.
func TestAutoConditionNeedsAllPolicies(t *testing.T) {
	e := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 10}})
	type pol struct{ mode, cond string }
	for _, c := range []struct {
		name string
		pols []pol
		want string
	}{
		{"condition and manual", []pol{{access.ModeManual, "true"}, {access.ModeManual, ""}}, access.StatusPending},
		{"two conditions", []pol{{access.ModeManual, "true"}, {access.ModeManual, "context.risk < 30"}}, access.StatusApproved},
		{"condition and auto", []pol{{access.ModeManual, "true"}, {access.ModeAuto, ""}}, access.StatusApproved},
		{"false condition and auto", []pol{{access.ModeManual, "context.risk < 5"}, {access.ModeAuto, ""}}, access.StatusPending},
	} {
		r := dbtest.Resource(t, e.pool, e.f.OrgID, strings.ReplaceAll(c.name, " ", "-"), nil)
		for i, p := range c.pols {
			e.policy(t, fmt.Sprintf("%s %d", c.name, i), p.mode, r, p.cond)
		}
		assert.Equal(t, c.want, e.request(t, r).Status, c.name)
	}
}

// TestAutoConditionScope: break-glass keeps its branch; commands and plans
// get the risk and are never auto-approved by a condition.
func TestAutoConditionScope(t *testing.T) {
	e := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 0}})
	p := e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "true")
	_, err := e.pool.Exec(bg, "UPDATE approval_policy SET break_glass = true WHERE id = $1", p)
	require.NoError(t, err)
	bgReq, err := e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID),
		access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "outage", BreakGlass: true})
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, bgReq.Status)
	assert.True(t, bgReq.BreakGlass)
	assert.Equal(t, new(0), e.storedRisk(t, bgReq.ID))
	assert.NotContains(t, e.createAudit(t, bgReq.ID), "auto_condition_policy_ids", "the break-glass branch, not the condition")
	assert.Contains(t, dbtest.AuditActions(t, e.pool), "access.break_glass")

	cmd, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	require.NoError(t, err)
	assert.Equal(t, access.StatusPending, cmd.Status)
	assert.Equal(t, new(0), e.storedRisk(t, cmd.ID))
	assert.InDelta(t, 0, e.createAudit(t, cmd.ID)["risk"], 0)
}

// TestAutoConditionWithRulePolicy: a matching policy with a module rule
// keeps the request manual under its rule.
func TestAutoConditionWithRulePolicy(t *testing.T) {
	e := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 10}})
	e.svc.AddRule(&testRule{name: "fake", notify: []uuid.UUID{e.f.AdminID}}, func() bool { return true })
	e.policy(t, "a", access.ModeManual, e.f.ResourceID, "true")
	assert.Equal(t, access.StatusApproved, e.request(t, e.f.ResourceID).Status, "control: the condition alone approves")

	r := dbtest.Resource(t, e.pool, e.f.OrgID, "db", nil)
	e.policy(t, "a2", access.ModeManual, r, "true")
	b := e.policy(t, "b", access.ModeManual, r, "")
	_, err := e.pool.Exec(bg, "UPDATE approval_policy SET rule = 'fake' WHERE id = $1", b)
	require.NoError(t, err)
	a := e.request(t, r)
	assert.Equal(t, access.StatusPending, a.Status)
	assert.Equal(t, "fake", a.Rule)
	assert.Equal(t, &b, a.PolicyID)
}
