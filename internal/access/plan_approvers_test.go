package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestPlanApprovers: only who may approve a command on the resource of every
// step approves the plan. Steps on r1 (agent policy, approvers bob and the
// admin) and r2 (no policy: owner and admin): bob may not, the admin may.
// The sponsor, here the admin, does not approve the plan of own agent while
// others may approve its steps, even if nobody may approve all of them. Only
// those who may decide get the mail and see can_decide.
func TestPlanApprovers(t *testing.T) {
	e := newPlanEnv(t)
	r1 := dbtest.Resource(t, e.pool, e.f.OrgID, "r1", nil)
	dbtest.Resource(t, e.pool, e.f.OrgID, "r2", nil)
	bob := e.f.OtherMemberID
	pol := e.f.ApprovalPolicy(t, e.pool, "agents", access.ModeManual, onResource(r1), `{"all_agents": true}`,
		`{"users": ["`+bob.String()+`", "`+e.f.AdminID.String()+`"]}`)
	plan := e.propose(t, 0, "r1", "make deploy", "r2", "make deploy")
	assert.ElementsMatch(t, []string{emailOf(t, e.pool, e.f.AdminID)}, e.q.To("access_request"),
		"bob may not approve the step on r2, the owner not the one on r1")
	assert.Equal(t, &pol, plan.PolicyID)

	canDecide := func(user uuid.UUID) bool {
		t.Helper()
		v, err := e.svc.GetRequest(bg, e.f.Principal(user), plan.ID)
		if err != nil {
			require.ErrorIs(t, err, apperr.ErrNotFound)
			return false
		}
		return v.CanDecide
	}
	assert.False(t, canDecide(bob))
	assert.False(t, canDecide(e.f.OwnerID))
	assert.True(t, canDecide(e.f.AdminID))
	_, err := e.svc.Decide(bg, e.f.Principal(bob), plan.ID, true, "")
	assert.ErrorIs(t, err, apperr.ErrNotFound, "bob does not see a plan he cannot decide")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), plan.ID, true, "")
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "the owner may not approve the step on r1")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), plan.ID, true, "")
	require.NoError(t, err)

	_, adminRun := e.agentRun(t, e.f.AdminID, "admins")
	_, err = e.svc.ProposePlan(bg, adminRun, access.PlanInput{Steps: planSteps("r1", "make deploy", "r2", "make deploy")})
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.ErrorContains(t, err, "no one can approve this request", "bob approves on r1 only, the owner on r2 only")

	setPolicy(t, e.pool, pol, `four_eyes = true, approvers = '{"users": ["`+e.f.AdminID.String()+`", "`+e.f.OwnerID.String()+`"]}'`)
	four, err := e.svc.ProposePlan(bg, adminRun, access.PlanInput{Steps: planSteps("r1", "make deploy", "r2", "make deploy")})
	require.NoError(t, err)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), four.ID, true, "")
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "four eyes on a step: not the sponsor")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), four.ID, false, "")
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "nor denies own")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), four.ID, true, "")
	require.NoError(t, err, "another approver of every step")
}

// TestPlanNoApprover: a plan nobody may approve is refused.
func TestPlanNoApprover(t *testing.T) {
	e := newPlanEnv(t)
	r1 := dbtest.Resource(t, e.pool, e.f.OrgID, "r1", nil)
	e.f.ApprovalPolicy(t, e.pool, "agents", access.ModeManual, onResource(r1), `{"all_agents": true}`,
		`{"users": ["`+e.f.OtherMemberID.String()+`"]}`)
	_, err := e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("r1", "make", "web", "make")})
	assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Zero(t, approvals(t, e.pool))
}

// TestGetRequestPlanSteps: a plan reads back with kind plan, its steps with
// classes and decision, to its requester and in lists of its run.
func TestGetRequestPlanSteps(t *testing.T) {
	e := newPlanEnv(t)
	plan := e.propose(t, 0, "web", "ls", "web", "make deploy", "web", "rm -rf /")
	v, err := e.svc.GetRequest(bg, e.p, plan.ID)
	require.NoError(t, err)
	assert.Equal(t, access.KindPlan, v.Kind)
	require.Len(t, v.Steps, 3)
	assert.Equal(t, []string{"write"}, v.Steps[1].Classes)
	assert.Equal(t, access.DecisionDeny, v.Steps[2].Decision)
	assert.False(t, v.CanDecide, "the sponsor's own run token")

	list, _, err := e.svc.ListRequests(bg, e.f.Principal(e.f.AdminID), access.RequestFilter{Scope: access.ScopeToApprove})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Len(t, list[0].Steps, 3)
	assert.True(t, list[0].CanDecide)
}
