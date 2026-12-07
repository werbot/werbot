package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// stepPast moves approval id to step with its deadline one second ago; the
// approval's own deadline stays in the future.
func (e ruleEnv) stepPast(t *testing.T, id uuid.UUID, step int) {
	t.Helper()
	_, err := e.pool.Exec(bg, "UPDATE approval SET step = $2, step_deadline = now() - interval '1 second' WHERE id = $1", id, step)
	require.NoError(t, err)
}

func TestExpireStepDeadline(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	fresh := e.pending(t)
	e.stepPast(t, a.ID, 1)
	e.q.Reset()

	n, err := e.svc.Expire(bg)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.Equal(t, access.StatusExpired, status(t, e.pool, a.ID))
	assert.Equal(t, access.StatusPending, status(t, e.pool, fresh.ID), "control: no step deadline passed")
	assert.Equal(t, []map[string]any{{"kind": "access", "step": float64(1)}}, eventData(t, e.pool, "approval.expire", a.ID))
	require.Equal(t, []string{emailOf(t, e.pool, e.f.MemberID)}, e.q.To("access_decision"))
	assert.Equal(t, "expired", e.q.Of("access_decision")[0].Data["status"])
}

// TestExpireLastStepNeverApproves: the last step times out short of its
// approvals; the job expires the request and nothing approves it later.
func TestExpireLastStepNeverApproves(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err)
	require.Equal(t, access.StatusPending, status(t, e.pool, a.ID), "one of two approvals")
	e.stepPast(t, a.ID, 0)

	n, err := e.svc.Expire(bg)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.Equal(t, access.StatusExpired, status(t, e.pool, a.ID))
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "request expired")
	assert.Empty(t, grants(t, e.pool, a.ID))
}

// TestDecideAfterStepDeadline: before the job runs, a vote past the step
// deadline is refused as expired and leaves no vote, under the core rule and
// under a module rule whose answer would only move the step.
func TestDecideAfterStepDeadline(t *testing.T) {
	e := newRuleEnv(t)
	ruled := e.pending(t)
	setPolicy(t, e.pool, e.policy, "rule = NULL")
	core := pending(t, e.svc, e.f, e.f.MemberID)
	for name, id := range map[string]uuid.UUID{"rule": ruled.ID, "core": core.ID} {
		e.stepPast(t, id, 0)
		_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), id, true, "")
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
		assert.ErrorContains(t, err, "request expired", name)
		assert.Empty(t, votes(t, e.pool, id), name)
		assert.Equal(t, access.StatusPending, status(t, e.pool, id), name)
		_, step, _, _ := e.row(t, id)
		assert.Zero(t, step, name)
	}
}

// A pending command approval past its step deadline is not reused before the
// expire job runs: it can no longer be decided.
func TestCommandReuseStepPast(t *testing.T) {
	e := newRuleEnv(t)
	agents := e.f.ApprovalPolicy(t, e.pool, "agents", access.ModeManual, onResource(e.f.ResourceID), `{"all_agents": true}`, noOne)
	setPolicy(t, e.pool, agents, "rule = 'fake'")
	in := commandInput(e.f)
	in.AgentRunID = agentRunOf(t, e.pool, e.f, e.f.MemberID, "a1")
	first, err := e.svc.RequestCommandApproval(bg, in)
	require.NoError(t, err)
	got, err := e.svc.RequestCommandApproval(bg, in)
	require.NoError(t, err)
	require.Equal(t, first.ID, got.ID, "positive control: reused before the step deadline")

	e.stepPast(t, first.ID, 0)
	got, err = e.svc.RequestCommandApproval(bg, in)
	require.NoError(t, err)
	assert.NotEqual(t, first.ID, got.ID, "past the step deadline: a new approval")
	assert.Equal(t, access.StatusPending, got.Status)
}
