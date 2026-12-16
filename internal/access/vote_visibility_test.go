package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// addApprover adds user to step of approval id as a module would.
func addApprover(t *testing.T, pool *pgxpool.Pool, f dbtest.Fixture, id, user uuid.UUID, step int) {
	t.Helper()
	_, err := pool.Exec(bg, "INSERT INTO approval_approver (approval_id, org_id, step, user_id, source) VALUES ($1, $2, $3, $4, 'oncall')",
		id, f.OrgID, step, user)
	require.NoError(t, err)
}

// toApprove lists the ids of the to_approve scope of user.
func toApprove(t *testing.T, svc *access.Service, f dbtest.Fixture, user uuid.UUID) []uuid.UUID {
	t.Helper()
	vs, _, err := svc.ListRequests(bg, f.Principal(user), access.RequestFilter{Scope: access.ScopeToApprove})
	require.NoError(t, err)
	var out []uuid.UUID
	for _, v := range vs {
		out = append(out, v.ID)
	}
	return out
}

// TestVisibilityApproversAndVoters: an approver added to the approval sees
// it, may decide it and finds it in to_approve; a voter keeps seeing the
// request after the decision, also once no longer an approver.
func TestVisibilityApproversAndVoters(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	team := dbtest.Team(t, pool, f.OrgID, f.AdminID)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, `{"teams": ["`+team.String()+`"]}`)
	a := pending(t, svc, f, f.MemberID)

	_, err := svc.GetRequest(bg, f.Principal(f.OtherMemberID), a.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound, "positive control: not an approver yet")
	assert.Empty(t, toApprove(t, svc, f, f.OtherMemberID))
	addApprover(t, pool, f, a.ID, f.OtherMemberID, 0)
	v, err := svc.GetRequest(bg, f.Principal(f.OtherMemberID), a.ID)
	require.NoError(t, err)
	assert.True(t, v.CanDecide)
	assert.Equal(t, []uuid.UUID{a.ID}, toApprove(t, svc, f, f.OtherMemberID))

	got, err := svc.Decide(bg, f.Principal(f.OtherMemberID), a.ID, true, "on call")
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, got.Status)
	v, err = svc.GetRequest(bg, f.Principal(f.OtherMemberID), a.ID)
	require.NoError(t, err)
	assert.False(t, v.CanDecide)
	require.Len(t, v.Votes, 1)
	login := loginOf(t, pool, f.OtherMemberID)
	assert.Equal(t, access.Vote{UserID: f.OtherMemberID, Login: login, Step: 0, Decision: "approve", Via: "ui", Comment: "on call",
		CreatedAt: v.Votes[0].CreatedAt}, v.Votes[0])

	b := pending(t, svc, f, f.MemberID)
	_, err = svc.Decide(bg, f.Principal(f.AdminID), b.ID, false, "")
	require.NoError(t, err)
	_, err = pool.Exec(bg, "DELETE FROM team_member WHERE team_id = $1", team)
	require.NoError(t, err)
	_, err = svc.GetRequest(bg, f.Principal(f.AdminID), b.ID)
	require.NoError(t, err, "admin sees every request")
	_, err = pool.Exec(bg, "UPDATE membership SET role = 'member' WHERE user_id = $1", f.AdminID)
	require.NoError(t, err)
	v, err = svc.GetRequest(bg, f.Principal(f.AdminID), b.ID)
	require.NoError(t, err, "the voter keeps seeing the request")
	assert.Len(t, v.Votes, 1)
	_, err = svc.GetRequest(bg, f.Principal(f.OtherMemberID), b.ID)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "an approver of another request does not see this one")
}

// TestApproverMustBeEnabled: a disabled member added as an approver neither
// sees nor decides the request; no vote is written.
func TestApproverMustBeEnabled(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID)
	addApprover(t, pool, f, a.ID, f.OtherMemberID, 0)
	_, err := svc.GetRequest(bg, f.Principal(f.OtherMemberID), a.ID)
	require.NoError(t, err, "positive control: an enabled approver sees it")

	_, err = pool.Exec(bg, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", f.OtherMemberID)
	require.NoError(t, err)
	_, err = svc.GetRequest(bg, f.Principal(f.OtherMemberID), a.ID)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	_, err = svc.Decide(bg, f.Principal(f.OtherMemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Empty(t, votes(t, pool, a.ID))
	assert.Equal(t, access.StatusPending, status(t, pool, a.ID))
}

func loginOf(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) (login string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(bg, "SELECT login FROM users WHERE id = $1", id).Scan(&login))
	return login
}

// TestApproverOfCurrentStep: an added approver decides only the current
// step and never as the requester; one of another step only sees it.
func TestApproverOfCurrentStep(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID)
	addApprover(t, pool, f, a.ID, f.OtherMemberID, 1)
	addApprover(t, pool, f, a.ID, f.MemberID, 0)
	v, err := svc.GetRequest(bg, f.Principal(f.OtherMemberID), a.ID)
	require.NoError(t, err, "an approver of any step sees the request")
	assert.False(t, v.CanDecide)
	_, err = svc.Decide(bg, f.Principal(f.OtherMemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.ErrorContains(t, err, "you cannot decide this request", "step 1 is not the current step")
	_, err = svc.Decide(bg, f.Principal(f.MemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "the requester as an added approver")
	assert.Empty(t, votes(t, pool, a.ID))

	_, err = pool.Exec(bg, "UPDATE approval SET step = 1 WHERE id = $1", a.ID)
	require.NoError(t, err)
	_, err = svc.Decide(bg, f.Principal(f.OtherMemberID), a.ID, true, "")
	require.NoError(t, err, "positive control: the approver of the current step")
	assert.Equal(t, []voteRow{{f.OtherMemberID, 1, "approve", "ui", ""}}, votes(t, pool, a.ID))
}
