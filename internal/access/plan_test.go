package access_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestProposePlan: a plan with a step that needs an approval is one pending
// approval of kind plan of the run, its steps stored with the SHA-256 of
// their text, audited and mailed to the approvers (owner and admin without
// policies). It waits until request_pending_ttl, never past the run.
func TestProposePlan(t *testing.T) {
	e := newPlanEnv(t)
	e.set.S.RequestPendingTTL = 2 * time.Hour
	a := e.propose(t, 0, "web", "ls", "web", "systemctl restart nginx", "web", "rm -rf /")

	assert.Equal(t, access.KindPlan, a.Kind)
	assert.Equal(t, access.StatusPending, a.Status)
	assert.Equal(t, &e.run, a.AgentRunID)
	assert.Equal(t, e.f.MemberID, a.RequesterID)
	assert.Equal(t, time.Hour, a.Duration, "ttl 0: one hour")
	var runEnd time.Time
	require.NoError(t, e.pool.QueryRow(bg, "SELECT expires_at FROM agent_run WHERE id = $1", e.run).Scan(&runEnd))
	assert.WithinDuration(t, runEnd, a.ExpiresAt, time.Second, "the run ends before request_pending_ttl")

	want := []access.PlanStep{
		{Idx: 0, ResourceID: e.f.ResourceID, Resource: "web", Text: "ls", SHA256: textSum("ls"), Classes: []string{"read"}, Decision: access.DecisionAllow},
		{Idx: 1, ResourceID: e.f.ResourceID, Resource: "web", Text: "systemctl restart nginx", SHA256: textSum("systemctl restart nginx"),
			Classes: []string{"write"}, Decision: access.DecisionApproval},
		{Idx: 2, ResourceID: e.f.ResourceID, Resource: "web", Text: "rm -rf /", SHA256: textSum("rm -rf /"), Classes: []string{"destructive"},
			Decision: access.DecisionDeny},
	}
	assert.Equal(t, want, a.Steps)
	got, err := e.svc.GetRequest(bg, e.f.Principal(e.f.OwnerID), a.ID)
	require.NoError(t, err)
	assert.Equal(t, want, got.Steps, "stored as proposed")

	assert.Equal(t, []map[string]any{{"kind": "plan", "steps": 3.0}}, eventData(t, e.pool, "access.request.create", a.ID))
	assert.ElementsMatch(t, []string{emailOf(t, e.pool, e.f.OwnerID), emailOf(t, e.pool, e.f.AdminID)}, e.q.To("access_request"))
	mail := e.q.Of("access_request")[0].Data
	assert.Equal(t, "web: ls\nweb: systemctl restart nginx\nweb: rm -rf /\n", mail["command"])
	assert.Equal(t, "https://werbot.test/activity/requests?id="+a.ID.String(), mail["url"])

	e.set.S.RequestPendingTTL = 10 * time.Minute
	short := e.propose(t, 30*time.Minute, "web", "make deploy")
	assert.WithinDuration(t, time.Now().Add(10*time.Minute), short.ExpiresAt, 5*time.Second, "request_pending_ttl first")
	assert.Equal(t, 30*time.Minute, short.Duration)
}

// TestPlanMailCapped: the steps in the mail stop at 4 KiB of valid UTF-8.
func TestPlanMailCapped(t *testing.T) {
	e := newPlanEnv(t)
	e.propose(t, 0, "web", strings.Repeat("я", 3000))
	got := e.q.Of("access_request")[0].Data["command"]
	assert.LessOrEqual(t, len(got), 4096)
	assert.True(t, strings.HasPrefix(got, "web: яя"))
	assert.NotContains(t, got, "�")
}

// TestProposePlanStepUnavailable: a step the evaluator cannot decide yet
// fails the plan retryably: no approval, no mail, never not_required.
func TestProposePlanStepUnavailable(t *testing.T) {
	e := newPlanEnv(t)
	_, err := e.svc.ProposePlan(bg, e.p, access.PlanInput{Reason: "deploy", Steps: planSteps("web", "systemctl restart nginx", "web", "transient")})
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.Zero(t, approvals(t, e.pool))
	assert.Empty(t, e.q.Sent())
}

// TestProposePlanNothingToApprove: with no step that needs an approval no
// approval is stored; the steps come back with their decisions.
func TestProposePlanNothingToApprove(t *testing.T) {
	e := newPlanEnv(t)
	a := e.propose(t, 0, "web", "ls", "web", "rm -rf /")
	assert.Equal(t, uuid.Nil, a.ID)
	require.Len(t, a.Steps, 2)
	assert.Equal(t, access.DecisionAllow, a.Steps[0].Decision)
	assert.Equal(t, access.DecisionDeny, a.Steps[1].Decision)
	assert.Zero(t, approvals(t, e.pool))
	assert.Empty(t, e.q.Sent())
}

// TestProposePlanValidation: only a run token with an active run proposes a
// plan of 1–50 steps of 1–65 536 bytes (262 144 in all) on known resources,
// with a ttl of 1m–1h; without an evaluator plans are unavailable.
func TestProposePlanValidation(t *testing.T) {
	e := newPlanEnv(t)
	one := planSteps("web", "make")
	many := make([]access.PlanStepInput, 51)
	for i := range many {
		many[i] = access.PlanStepInput{Resource: "web", Text: "make"}
	}
	big := strings.Repeat("x", 60000)
	invalid := map[string]access.PlanInput{
		"no steps":         {},
		"51 steps":         {Steps: many},
		"empty text":       {Steps: planSteps("web", "")},
		"text 65537 bytes": {Steps: planSteps("web", strings.Repeat("x", 65537))},
		"sum 262145 bytes": {Steps: planSteps("web", big, "web", big, "web", big, "web", big, "web", strings.Repeat("x", 22145))},
		"NUL in text":      {Steps: planSteps("web", "ls\x00")},
		"ttl 30s":          {Steps: one, TTL: 30 * time.Second},
		"ttl 2h":           {Steps: one, TTL: 2 * time.Hour},
		"reason too long":  {Steps: one, Reason: strings.Repeat("r", 1025)},
		"unknown resource": {Steps: planSteps("web", "make", "nope", "make")},
	}
	for name, in := range invalid {
		_, err := e.svc.ProposePlan(bg, e.p, in)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	_, err := e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("web", "make", "nope", "make")})
	assert.EqualError(t, err, `invalid argument: unknown resource "nope"`)
	hidden := e.queryResource(t, "secret")
	e.plans.hidden[hidden] = true
	_, err = e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("web", "make", "secret", strings.Repeat("x", 20000))})
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument, "inaccessible resource")
	assert.EqualError(t, err, `invalid argument: unknown resource "secret"`, "an inaccessible resource looks like an unknown name")
	_, err = e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("web", big, "web", big, "web", big, "web", big, "web", strings.Repeat("x", 22144))})
	assert.NoError(t, err, "262 144 bytes in all")

	person := e.f.Principal(e.f.MemberID)
	_, err = e.svc.ProposePlan(bg, person, access.PlanInput{Steps: one})
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "a person")
	noRun := e.p
	noRun.RunID = nil
	_, err = e.svc.ProposePlan(bg, noRun, access.PlanInput{Steps: one})
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "an agent without a run")

	_, err = e.pool.Exec(bg, "UPDATE agent_run SET status = 'ended', ended_at = now() WHERE id = $1", e.run)
	require.NoError(t, err)
	_, err = e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: one})
	assert.ErrorIs(t, err, apperr.ErrFailedPrecondition, "ended run")
	assert.ErrorContains(t, err, "agent run is not active")
	_, other := e.agentRun(t, e.f.OtherMemberID, "other")
	stolen := e.p
	stolen.RunID = other.RunID
	_, err = e.svc.ProposePlan(bg, stolen, access.PlanInput{Steps: one})
	assert.ErrorIs(t, err, apperr.ErrFailedPrecondition, "a run of another agent")

	_, live := e.agentRun(t, e.f.MemberID, "live")
	_, err = access.New(e.app, e.q, e.set, access.Config{}).ProposePlan(bg, live, access.PlanInput{Steps: one})
	assert.ErrorIs(t, err, apperr.ErrUnavailable, "no evaluator")
	assert.Equal(t, 1, approvals(t, e.pool), "only the plan of 262 144 bytes")
}

// TestPlanQueryStepCanonical: a query step stores the canonical approval
// text the evaluator gives (O2) and its SHA-256, not the text as sent.
func TestPlanQueryStepCanonical(t *testing.T) {
	e := newPlanEnv(t)
	db := e.queryResource(t, "db")
	a := e.propose(t, 0, "db", "UPDATE t SET a = 1 WHERE id = 1")
	require.Len(t, a.Steps, 1)
	assert.Equal(t, db, a.Steps[0].ResourceID)
	assert.Equal(t, canonical("UPDATE t SET a = 1 WHERE id = 1"), a.Steps[0].Text)
	assert.Equal(t, textSum(canonical("UPDATE t SET a = 1 WHERE id = 1")), a.Steps[0].SHA256)
}

// TestPlanQueryStepTooLong: the gateway approves no query text over 16 384
// bytes, so a query step whose approval text is longer is refused; a command
// step of that size is not.
func TestPlanQueryStepTooLong(t *testing.T) {
	e := newPlanEnv(t)
	e.queryResource(t, "db")
	long := strings.Repeat("x", 16384-len(canonical("")))
	_, err := e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("db", long)})
	require.NoError(t, err, "16 384 bytes of approval text")
	_, err = e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("db", long+"x")})
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "query step exceeds 16384 bytes")
	_, err = e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("web", strings.Repeat("x", 20000))})
	assert.NoError(t, err, "a command step")
}

// TestPlanCompilesOnce: the evaluation begins once for all steps of a plan. A name nobody has
// is refused in its turn, after the steps before it, as one out of reach: the time of the
// answer does not tell them apart. An agent that has just gone reaches nothing.
func TestPlanCompilesOnce(t *testing.T) {
	e := newPlanEnv(t)
	in := access.PlanInput{Reason: "deploy"}
	for range access.PlanMaxSteps {
		in.Steps = append(in.Steps, planSteps("web", "make")...)
	}
	a, err := e.svc.ProposePlan(bg, e.p, in)
	require.NoError(t, err)
	assert.Len(t, a.Steps, access.PlanMaxSteps)
	assert.Equal(t, 1, e.plans.begun)
	e.plans.evaluated = 0
	_, err = e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("web", "make", "nope", "make")})
	require.EqualError(t, err, `invalid argument: unknown resource "nope"`)
	assert.Equal(t, 2, e.plans.begun)
	assert.Equal(t, 1, e.plans.evaluated, "the step before it")
	e.plans.gone = true
	_, err = e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("web", "make")})
	assert.EqualError(t, err, `invalid argument: unknown resource "web"`)
}
