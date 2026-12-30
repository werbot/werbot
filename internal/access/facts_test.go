package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// deny adds a session.deny audit row of user in the organization of f, ago before now.
func deny(t *testing.T, e *ctxEnv, user uuid.UUID, ago string) {
	t.Helper()
	_, err := e.pool.Exec(bg, "SELECT werbot_month_partitions('audit_event', now() - $1::interval, now())", ago)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, created_at)
		VALUES ($1, $2, 'user', 'session.deny', now() - $3::interval)`, e.f.OrgID, user, ago)
	require.NoError(t, err)
}

// last is the newest approval pc was called with.
func last(t *testing.T, pc *testContext) sdk.Approval {
	t.Helper()
	got := pc.calls()
	require.NotEmpty(t, got)
	return got[len(got)-1]
}

// TestApprovalFacts: providers see the classes, the resource labels (the
// selector of a selector request, one entry per plan step), break-glass,
// the agent run and the requester's denials of the last 24 hours.
func TestApprovalFacts(t *testing.T) {
	pc := &testContext{name: "risk", attrs: map[string]any{}}
	e := newCtxEnv(t, pc)
	prod := dbtest.Resource(t, e.pool, e.f.OrgID, "prod", map[string]string{"env": "prod"})
	deny(t, e, e.f.MemberID, "1 hour")
	deny(t, e, e.f.MemberID, "23 hours")
	deny(t, e, e.f.MemberID, "25 hours")
	deny(t, e, e.f.OtherMemberID, "1 hour")

	in := commandInput(e.f)
	in.ResourceID = prod
	_, err := e.svc.RequestCommandApproval(bg, in)
	require.NoError(t, err)
	a := last(t, pc)
	assert.Equal(t, []string{"destructive"}, a.Classes)
	assert.Equal(t, []map[string]string{{"env": "prod"}}, a.ResourceLabels)
	assert.Equal(t, 2, a.RecentDenials, "two in the 24 hours before, not the older one or another user's")
	assert.False(t, a.BreakGlass)
	assert.Nil(t, a.AgentRunID)

	e.f.ApprovalPolicy(t, e.pool, "team", access.ModeManual, `{"labels": {"team": "db"}}`, allUsers, noOne)
	dbtest.Resource(t, e.pool, e.f.OrgID, "db", map[string]string{"team": "db"})
	_, err = e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), access.CreateRequestInput{Selector: map[string]string{"team": "db"}, Reason: "x"})
	require.NoError(t, err)
	a = last(t, pc)
	assert.Equal(t, []map[string]string{{"team": "db"}}, a.ResourceLabels, "the selector")
	assert.Nil(t, a.Classes)

	bgPolicy := e.f.ApprovalPolicy(t, e.pool, "bg", access.ModeManual, onResource(prod), allUsers, noOne)
	_, err = e.pool.Exec(bg, "UPDATE approval_policy SET break_glass = true WHERE id = $1", bgPolicy)
	require.NoError(t, err)
	_, err = e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &prod, Reason: "outage", BreakGlass: true})
	require.NoError(t, err)
	assert.True(t, last(t, pc).BreakGlass)
}

// TestApprovalFactsPlan: a plan has the union of its steps' classes and
// the labels of each step's resource; an agent's approval counts the
// sponsor's denials and carries its run.
func TestApprovalFactsPlan(t *testing.T) {
	pe := newPlanEnv(t)
	pc := &testContext{name: "risk", attrs: map[string]any{}}
	svc := access.New(pe.app, pe.q, pe.set, access.Config{WebURL: "https://werbot.test", Plans: pe.plans, EvalCondition: fakeEval})
	svc.AddPolicyContext(pc, always, func() {})
	dbtest.Resource(t, pe.pool, pe.f.OrgID, "db", map[string]string{"team": "db"})
	_, err := pe.pool.Exec(bg, `INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action) VALUES ($1, $2, 'user', 'session.deny')`,
		pe.f.OrgID, pe.f.MemberID)
	require.NoError(t, err)

	_, err = svc.ProposePlan(bg, pe.p, access.PlanInput{Reason: "deploy", Steps: planSteps("web", "deploy", "db", "ls")})
	require.NoError(t, err)
	a := last(t, pc)
	assert.Equal(t, "plan", a.Kind)
	assert.Equal(t, []string{"read", "write"}, a.Classes)
	assert.Equal(t, []map[string]string{{}, {"team": "db"}}, a.ResourceLabels)
	assert.Equal(t, &pe.run, a.AgentRunID)
	assert.Equal(t, 1, a.RecentDenials, "the sponsor's")
}
