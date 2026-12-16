package access_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

func TestRuleRequesterNeverVotes(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.MemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.ErrorContains(t, err, "you cannot decide this request", "Eligible says yes to everyone")

	agents := e.f.ApprovalPolicy(t, e.pool, "agents", access.ModeManual, onResource(e.f.ResourceID), `{"all_agents": true}`, noOne)
	setPolicy(t, e.pool, agents, "rule = 'fake'")
	for i, fourEyes := range []bool{false, true} {
		setPolicy(t, e.pool, agents, map[bool]string{false: "four_eyes = false", true: "four_eyes = true"}[fourEyes])
		in := commandInput(e.f)
		in.AgentRunID = agentRunOf(t, e.pool, e.f, e.f.MemberID, []string{"s1", "s2"}[i])
		c, err := e.svc.RequestCommandApproval(bg, in)
		require.NoError(t, err)
		_, err = e.svc.Decide(bg, e.f.Principal(e.f.MemberID), c.ID, true, "")
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, "the sponsor, four_eyes %v", fourEyes)
		assert.Empty(t, votes(t, e.pool, c.ID))
	}
	assert.Empty(t, votes(t, e.pool, a.ID))
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err, "positive control: another eligible user votes")
}

func TestRuleEligibleGatesVote(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	e.rule.set(func(r *testRule) { r.eligible = onlyUsers() })
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "admin sees it but is not eligible")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrNotFound, "a member who is not eligible does not see it")

	e.rule.set(func(r *testRule) {
		r.eligible = func(sdk.Approval, uuid.UUID) (bool, error) { return false, errors.New("boom") }
	})
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "approval rule failed")
	e.rule.set(func(r *testRule) { r.eligible = func(sdk.Approval, uuid.UUID) (bool, error) { panic("eligible") } })
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	assert.ErrorContains(t, err, "approval rule failed", "a panic is contained")
	assert.Empty(t, votes(t, e.pool, a.ID))

	e.rule.set(func(r *testRule) { r.eligible = onlyUsers(e.f.OtherMemberID) })
	_, err = e.pool.Exec(bg, "UPDATE approval SET step = 2 WHERE id = $1", a.ID)
	require.NoError(t, err)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, []voteRow{{e.f.OtherMemberID, 2, "approve", "ui", ""}}, votes(t, e.pool, a.ID), "the vote of the current step")
}

func TestRuleOneVotePerPerson(t *testing.T) {
	e := newRuleEnv(t)
	e.rule.set(func(r *testRule) {
		r.evaluate = func(_ sdk.Approval, _ json.RawMessage, votes []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalPending, Step: len(votes), Notify: []uuid.UUID{e.f.AdminID}}, nil
		}
	})
	a := e.pending(t)
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err)
	_, step, _, _ := e.row(t, a.ID)
	require.Equal(t, 1, step, "the rule moved to step 1")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "you have already voted on this request")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, true, "")
	require.NoError(t, err, "positive control: someone else votes on step 1")
	assert.Len(t, votes(t, e.pool, a.ID), 2)
}

func TestRuleEvaluateErrorDenies(t *testing.T) {
	cases := map[string]func(a sdk.Approval, _ json.RawMessage, _ []sdk.Vote) (sdk.Evaluation, error){
		"error": func(sdk.Approval, json.RawMessage, []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{}, errors.New("boom")
		},
		"panic": func(sdk.Approval, json.RawMessage, []sdk.Vote) (sdk.Evaluation, error) { panic("evaluate") },
		"status": func(a sdk.Approval, _ json.RawMessage, _ []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: "bogus", Step: a.Step}, nil
		},
		"step back": func(a sdk.Approval, _ json.RawMessage, _ []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalApproved, Step: a.Step - 1}, nil
		},
	}
	for name, eval := range cases {
		t.Run(name, func(t *testing.T) {
			e := newRuleEnv(t)
			a := e.pending(t)
			_, err := e.pool.Exec(bg, "UPDATE approval SET step = 1 WHERE id = $1", a.ID)
			require.NoError(t, err)
			e.rule.set(func(r *testRule) { r.evaluate = eval })
			got, err := e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, true, "yes")
			require.NoError(t, err)
			assert.Equal(t, access.StatusDenied, got.Status)
			_, _, decidedBy, comment := e.row(t, a.ID)
			assert.Nil(t, decidedBy)
			assert.Equal(t, "approval rule failed", comment)
			assert.Equal(t, []map[string]any{{"kind": "access", "comment": "yes", "via": "ui", "step": float64(1), "result": "denied",
				"rule_error": true}}, eventData(t, e.pool, "access.request.approve", a.ID))
			assert.Empty(t, grants(t, e.pool, a.ID))
			assert.Len(t, votes(t, e.pool, a.ID), 1, "the vote stays")
		})
	}
}

func TestRuleCannotApproveOnDeny(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	e.rule.set(func(r *testRule) {
		r.evaluate = func(sdk.Approval, json.RawMessage, []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalApproved}, nil
		}
	})
	got, err := e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, false, "no")
	require.NoError(t, err)
	assert.Equal(t, access.StatusDenied, got.Status)
	assert.Equal(t, true, eventData(t, e.pool, "access.request.deny", a.ID)[0]["rule_error"])
	assert.Empty(t, grants(t, e.pool, a.ID))
}

func TestRuleStepAdvanceNotifies(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	end := time.Now().Add(time.Hour)
	e.rule.set(func(r *testRule) {
		r.evaluate = func(sdk.Approval, json.RawMessage, []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalPending, Step: 1, StepDeadline: end, Notify: []uuid.UUID{e.f.OwnerID}}, nil
		}
	})
	e.q.Reset()
	got, err := e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, access.StatusPending, got.Status)
	_, step, _, _ := e.row(t, a.ID)
	assert.Equal(t, 1, step)
	var deadline time.Time
	require.NoError(t, e.pool.QueryRow(bg, "SELECT step_deadline FROM approval WHERE id = $1", a.ID).Scan(&deadline))
	assert.WithinDuration(t, end, deadline, time.Millisecond)
	assert.Equal(t, []string{emailOf(t, e.pool, e.f.OwnerID)}, e.q.To("access_request"))
	assert.Equal(t, []map[string]any{{"kind": "access", "comment": "", "via": "ui", "step": float64(0), "result": "pending"}},
		eventData(t, e.pool, "access.request.approve", a.ID))

	e.q.Reset()
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err)
	assert.Empty(t, e.q.To("access_request"), "the same step mails no one again")
}

// The mail of a new step of a command approval reads like its creation mail:
// the wait, not a duration of 0.
func TestRuleCommandStepMail(t *testing.T) {
	e := newRuleEnv(t)
	c, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	require.NoError(t, err)
	created := e.q.Of("access_request")[0].Data
	require.Equal(t, "5m", created["duration"], "positive control")
	e.rule.set(func(r *testRule) {
		r.evaluate = func(sdk.Approval, json.RawMessage, []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalPending, Step: 1, Notify: []uuid.UUID{e.f.OwnerID}}, nil
		}
	})
	e.q.Reset()
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), c.ID, true, "")
	require.NoError(t, err)
	mails := e.q.Of("access_request")
	require.Len(t, mails, 1)
	assert.Equal(t, created, mails[0].Data)
}

func TestRuleManagerDeny(t *testing.T) {
	e := newRuleEnv(t)
	e.rule.set(func(r *testRule) { r.eligible = onlyUsers(e.f.OtherMemberID) })
	a := e.pending(t)
	evals := e.rule.evalCount()
	got, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, false, "stop")
	require.NoError(t, err)
	assert.Equal(t, access.StatusDenied, got.Status)
	assert.Equal(t, evals, e.rule.evalCount(), "no Evaluate")
	assert.Equal(t, []voteRow{{e.f.AdminID, 0, "deny", "ui", "stop"}}, votes(t, e.pool, a.ID))

	b := e.pending(t)
	e.active.Store(false)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), b.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "approval rule unavailable")
	assert.Empty(t, votes(t, e.pool, b.ID))
	assert.Equal(t, access.StatusPending, status(t, e.pool, b.ID))
	got, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), b.ID, false, "")
	require.NoError(t, err, "a deny of a manager still decides")
	assert.Equal(t, access.StatusDenied, got.Status)
}

func TestRuleUnavailableAtVote(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	addApprover(t, e.pool, e.f, a.ID, e.f.OtherMemberID, 0)
	e.active.Store(false)
	for _, who := range []uuid.UUID{e.f.AdminID, e.f.OtherMemberID} {
		_, err := e.svc.Decide(bg, e.f.Principal(who), a.ID, true, "")
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		assert.ErrorContains(t, err, "approval rule unavailable")
	}
	assert.Empty(t, votes(t, e.pool, a.ID))
	assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID))
	e.active.Store(true)
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err, "positive control: the rule is back")
}

// TestRuleExpiredVerdict: a rule that answers expired expires the request
// like the job; the vote stays.
func TestRuleExpiredVerdict(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	e.rule.set(func(r *testRule) {
		r.evaluate = func(a sdk.Approval, _ json.RawMessage, _ []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalExpired, Step: a.Step}, nil
		}
	})
	e.q.Reset()
	got, err := e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, access.StatusExpired, got.Status)
	assert.Equal(t, access.StatusExpired, status(t, e.pool, a.ID))
	assert.Len(t, votes(t, e.pool, a.ID), 1)
	assert.Equal(t, []map[string]any{{"kind": "access", "step": float64(0)}}, eventData(t, e.pool, "approval.expire", a.ID))
	var kind string
	require.NoError(t, e.pool.QueryRow(bg, "SELECT actor_kind FROM audit_event WHERE action = 'approval.expire'").Scan(&kind))
	assert.Equal(t, "system", kind)
	assert.Equal(t, "expired", e.q.Of("access_decision")[0].Data["status"])
	assert.Empty(t, grants(t, e.pool, a.ID))
}
