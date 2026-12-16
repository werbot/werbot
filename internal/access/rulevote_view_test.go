package access_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestRuleCanDecide: CanDecide and to_approve show a request under a module
// rule to whom the rule finds eligible and who has not voted yet.
func TestRuleCanDecide(t *testing.T) {
	e := newRuleEnv(t)
	e.rule.set(func(r *testRule) {
		r.evaluate = func(a sdk.Approval, _ json.RawMessage, _ []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalPending, Step: a.Step, Notify: []uuid.UUID{e.f.AdminID}}, nil
		}
	})
	a := e.pending(t)
	canDecide := func(user uuid.UUID) bool {
		t.Helper()
		v, err := e.svc.GetRequest(bg, e.f.Principal(user), a.ID)
		require.NoError(t, err)
		return v.CanDecide
	}
	assert.True(t, canDecide(e.f.AdminID))
	assert.Equal(t, []uuid.UUID{a.ID}, toApprove(t, e.svc, e.f, e.f.AdminID))
	assert.False(t, canDecide(e.f.MemberID), "the requester")
	assert.Empty(t, toApprove(t, e.svc, e.f, e.f.MemberID))

	_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err)
	assert.False(t, canDecide(e.f.AdminID), "voted")
	assert.Empty(t, toApprove(t, e.svc, e.f, e.f.AdminID))
	assert.True(t, canDecide(e.f.OwnerID), "positive control: not voted yet")
}

// TestRuleVisibility: under a module rule an eligible member who is no
// policy approver sees the request and finds it in to_approve; a member the
// rule does not name does not see it.
func TestRuleVisibility(t *testing.T) {
	e := newRuleEnv(t)
	outsider := dbtest.User(t, e.pool, e.f.OrgID, principal.RoleMember)
	e.rule.set(func(r *testRule) { r.eligible = onlyUsers(e.f.OtherMemberID) })
	a := e.pending(t)
	v, err := e.svc.GetRequest(bg, e.f.Principal(e.f.OtherMemberID), a.ID)
	require.NoError(t, err)
	assert.True(t, v.CanDecide)
	assert.Equal(t, []uuid.UUID{a.ID}, toApprove(t, e.svc, e.f, e.f.OtherMemberID))
	_, err = e.svc.GetRequest(bg, e.f.Principal(outsider), a.ID)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Empty(t, toApprove(t, e.svc, e.f, outsider))
	_, err = e.svc.ExplainCommand(bg, e.f.Principal(outsider), a.ID)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "explain loads the same way")
}

// TestRuleDisabledMemberNeverVotes: a disabled member whom the rule still
// finds eligible neither sees nor decides the request.
func TestRuleDisabledMemberNeverVotes(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	_, err := e.svc.GetRequest(bg, e.f.Principal(e.f.OtherMemberID), a.ID)
	require.NoError(t, err, "positive control: an enabled eligible member sees it")
	_, err = e.pool.Exec(bg, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", e.f.OtherMemberID)
	require.NoError(t, err)
	_, err = e.svc.GetRequest(bg, e.f.Principal(e.f.OtherMemberID), a.ID)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Empty(t, votes(t, e.pool, a.ID))
	assert.Empty(t, eventData(t, e.pool, "access.request.approve", a.ID))
	assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID))
}
