package access_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

func TestRuleSelection(t *testing.T) {
	e := newRuleEnv(t)
	e.svc.AddRule(&testRule{name: "other"}, func() bool { return true })
	plain := e.f.ApprovalPolicy(t, e.pool, "a-plain", access.ModeManual, onResource(e.f.ResourceID), allUsers,
		`{"users": ["`+e.f.OtherMemberID.String()+`"]}`)
	a := e.pending(t)
	rule, _, _, _ := e.row(t, a.ID)
	require.NotNil(t, rule)
	assert.Equal(t, "fake", *rule)
	assert.Equal(t, &e.policy, a.PolicyID, "the policy of the rule, not the first manual one")

	conflict := e.ruledPolicy(t, "c-other", "other")
	before := approvals(t, e.pool)
	_, err := e.request()
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "conflicting approval rules")
	assert.Equal(t, before, approvals(t, e.pool))

	_, err = e.pool.Exec(bg, "DELETE FROM approval_policy WHERE id = ANY($1)", []uuid.UUID{e.policy, conflict})
	require.NoError(t, err)
	a = e.pending(t)
	rule, _, _, _ = e.row(t, a.ID)
	assert.Nil(t, rule, "no rule: the core rule")
	assert.Equal(t, &plain, a.PolicyID)

	second := e.ruledPolicy(t, "z-fake", "fake")
	first := e.ruledPolicy(t, "b-fake", "fake")
	a = e.pending(t)
	assert.Equal(t, &first, a.PolicyID, "the first policy of the rule by name")
	assert.NotEqual(t, &second, a.PolicyID)
}

func TestRuleSnapshotAtCreation(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	assert.Equal(t, []uuid.UUID{e.policy}, e.rule.snaps, "one Snapshot of the policy")
	var snap string
	require.NoError(t, e.pool.QueryRow(bg, "SELECT rule_snapshot::text FROM approval WHERE id = $1", a.ID).Scan(&snap))
	assert.JSONEq(t, `{"v":1}`, snap)

	e.rule.set(func(r *testRule) {
		r.snapshot = func(uuid.UUID, uuid.UUID) (json.RawMessage, error) { return json.RawMessage(`{"v":2}`), nil }
	})
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":1}`, e.rule.evals[len(e.rule.evals)-1], "evaluation reads the snapshot of the creation")
	assert.Len(t, e.rule.snaps, 1, "a vote takes no snapshot")
}

func TestRuleInitialEvaluation(t *testing.T) {
	e := newRuleEnv(t)
	end := time.Now().Add(10 * time.Minute)
	e.rule.set(func(r *testRule) {
		r.evaluate = func(a sdk.Approval, _ json.RawMessage, votes []sdk.Vote) (sdk.Evaluation, error) {
			assert.Empty(t, votes)
			assert.Equal(t, sdk.ApprovalPending, a.Status)
			return sdk.Evaluation{Status: sdk.ApprovalPending, StepDeadline: end, Notify: []uuid.UUID{e.f.OtherMemberID, e.f.AdminID, e.f.MemberID}}, nil
		}
	})
	a := e.pending(t)
	_, step, _, _ := e.row(t, a.ID)
	assert.Zero(t, step)
	var deadline time.Time
	require.NoError(t, e.pool.QueryRow(bg, "SELECT step_deadline FROM approval WHERE id = $1", a.ID).Scan(&deadline))
	assert.WithinDuration(t, end, deadline, time.Millisecond)
	assert.ElementsMatch(t, []string{emailOf(t, e.pool, e.f.OtherMemberID), emailOf(t, e.pool, e.f.AdminID)}, e.q.To("access_request"),
		"those the rule notifies, never the requester nor the owner")
}

func TestRuleCreateFailsClosed(t *testing.T) {
	e := newRuleEnv(t)
	refused := func(text string) {
		t.Helper()
		before := approvals(t, e.pool)
		_, err := e.request()
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		assert.ErrorContains(t, err, text)
		assert.Equal(t, before, approvals(t, e.pool), "no approval row")
	}
	e.pending(t) // positive control

	e.active.Store(false)
	refused("approval rule unavailable")
	e.active.Store(true)
	setPolicy(t, e.pool, e.policy, "rule = 'missing'")
	refused("approval rule unavailable")
	setPolicy(t, e.pool, e.policy, "rule = 'fake'")

	for _, snap := range []func(uuid.UUID, uuid.UUID) (json.RawMessage, error){
		func(uuid.UUID, uuid.UUID) (json.RawMessage, error) { return nil, errors.New("boom") },
		func(uuid.UUID, uuid.UUID) (json.RawMessage, error) {
			return json.RawMessage(`"` + strings.Repeat("x", 64<<10) + `"`), nil
		},
		func(uuid.UUID, uuid.UUID) (json.RawMessage, error) { return json.RawMessage(`{`), nil },
		func(uuid.UUID, uuid.UUID) (json.RawMessage, error) { panic("snapshot") },
	} {
		e.rule.set(func(r *testRule) { r.snapshot = snap })
		refused("approval rule failed")
	}
	e.rule.set(func(r *testRule) { r.snapshot = nil })

	e.rule.set(func(r *testRule) {
		r.evaluate = func(sdk.Approval, json.RawMessage, []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{}, errors.New("boom")
		}
	})
	refused("approval rule failed")
	for _, status := range []string{sdk.ApprovalDenied, sdk.ApprovalApproved, sdk.ApprovalExpired} {
		e.rule.set(func(r *testRule) {
			r.evaluate = func(sdk.Approval, json.RawMessage, []sdk.Vote) (sdk.Evaluation, error) {
				return sdk.Evaluation{Status: status, Notify: []uuid.UUID{e.f.AdminID}}, nil
			}
		})
		refused("no one can approve this request") // a first evaluation must leave the request pending
	}
	e.rule.set(func(r *testRule) { r.evaluate, r.notify = nil, []uuid.UUID{e.f.MemberID, uuid.New()} })
	refused("no one can approve this request") // only the requester and a stranger
}

func TestRuleCreateCommand(t *testing.T) {
	e := newRuleEnv(t)
	e.active.Store(false)
	_, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	assert.ErrorContains(t, err, "approval rule unavailable", "a command under the policy")
	e.active.Store(true)
	c, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	require.NoError(t, err)
	rule, _, _, _ := e.row(t, c.ID)
	require.NotNil(t, rule)
	assert.Equal(t, &e.policy, c.PolicyID)
}
