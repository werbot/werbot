package access_test

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
)

// voteRow is a stored approval_vote row.
type voteRow struct {
	UserID                 uuid.UUID
	Step                   int
	Decision, Via, Comment string
}

// votes returns the votes of approval id in insertion order.
func votes(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) []voteRow {
	t.Helper()
	rows, err := pool.Query(bg, "SELECT user_id, step, decision, via, comment FROM approval_vote WHERE approval_id = $1 ORDER BY created_at, user_id", id)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[voteRow])
	require.NoError(t, err)
	return out
}

func TestCoreRuleFirstVoteDecides(t *testing.T) {
	svc, pool, f, q, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID)
	q.Reset()
	got, err := svc.Decide(bg, f.Principal(f.AdminID), a.ID, true, "ok")
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, got.Status)
	assert.Equal(t, []voteRow{{f.AdminID, 0, "approve", "ui", "ok"}}, votes(t, pool, a.ID))
	assert.Len(t, grants(t, pool, a.ID), 1)
	assert.Equal(t, []map[string]any{{"kind": "access", "comment": "ok", "via": "ui", "step": float64(0), "result": "approved"}},
		eventData(t, pool, "access.request.approve", a.ID))
	assert.Equal(t, []string{"access.request.create", "access.request.approve", "access.grant.create"}, dbtest.AuditActions(t, pool))
	assert.Equal(t, []string{emailOf(t, pool, f.MemberID)}, q.To("access_decision"))
}

func TestCoreRuleDenyWritesVote(t *testing.T) {
	svc, pool, f, q, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID)
	got, err := svc.Decide(bg, f.Principal(f.OwnerID), a.ID, false, "not now")
	require.NoError(t, err)
	assert.Equal(t, access.StatusDenied, got.Status)
	assert.Equal(t, []voteRow{{f.OwnerID, 0, "deny", "ui", "not now"}}, votes(t, pool, a.ID))
	assert.Empty(t, grants(t, pool, a.ID))
	assert.Equal(t, []map[string]any{{"kind": "access", "comment": "not now", "via": "ui", "step": float64(0), "result": "denied"}},
		eventData(t, pool, "access.request.deny", a.ID))
	assert.Len(t, q.Of("access_decision"), 1)
}

func TestCoreRuleIneligibleNoVote(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID)
	_, err := svc.Decide(bg, f.Principal(f.MemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.ErrorContains(t, err, "you cannot decide this request", "the requester")
	_, err = svc.Decide(bg, f.Principal(f.OtherMemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.ErrorContains(t, err, "request not found", "a member outside the approvers does not see it")
	assert.Empty(t, votes(t, pool, a.ID))
	assert.Equal(t, access.StatusPending, status(t, pool, a.ID))
	_, err = svc.Decide(bg, f.Principal(f.AdminID), a.ID, true, "")
	require.NoError(t, err, "positive control: an approver decides")
	assert.Len(t, votes(t, pool, a.ID), 1)
}

func TestCoreRuleAfterDecision(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID)
	_, err := svc.Decide(bg, f.Principal(f.AdminID), a.ID, true, "")
	require.NoError(t, err)
	_, err = svc.Decide(bg, f.Principal(f.OwnerID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "request is not pending")
	_, err = svc.Decide(bg, f.Principal(f.OtherMemberID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrNotFound, "visibility before status")
	assert.Len(t, votes(t, pool, a.ID), 1)

	b := pending(t, svc, f, f.MemberID)
	v, err := svc.GetRequest(bg, f.Principal(f.AdminID), b.ID)
	require.NoError(t, err)
	require.True(t, v.CanDecide, "positive control: before the step deadline")
	_, err = pool.Exec(bg, "UPDATE approval SET step_deadline = now() - interval '1 second' WHERE id = $1", b.ID)
	require.NoError(t, err)
	v, err = svc.GetRequest(bg, f.Principal(f.AdminID), b.ID)
	require.NoError(t, err)
	assert.False(t, v.CanDecide, "past the step deadline")
	_, err = svc.Decide(bg, f.Principal(f.AdminID), b.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "request expired", "past the step deadline")
	assert.Empty(t, votes(t, pool, b.ID))
	assert.Equal(t, access.StatusPending, status(t, pool, b.ID))
}

// TestCoreRuleVoteOnce: a user with a vote on the approval cannot vote
// again; only the vote insert tells it.
func TestCoreRuleVoteOnce(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID)
	_, err := pool.Exec(bg, "INSERT INTO approval_vote (approval_id, org_id, user_id, decision) VALUES ($1, $2, $3, 'deny')", a.ID, f.OrgID, f.AdminID)
	require.NoError(t, err)
	v, err := svc.GetRequest(bg, f.Principal(f.AdminID), a.ID)
	require.NoError(t, err)
	assert.False(t, v.CanDecide, "a voter cannot decide again")
	v, err = svc.GetRequest(bg, f.Principal(f.OwnerID), a.ID)
	require.NoError(t, err)
	assert.True(t, v.CanDecide, "positive control: another approver can")
	_, err = svc.Decide(bg, f.Principal(f.AdminID), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "you have already voted on this request")
	assert.Equal(t, access.StatusPending, status(t, pool, a.ID))
	assert.Empty(t, grants(t, pool, a.ID))
	_, err = svc.Decide(bg, f.Principal(f.OwnerID), a.ID, true, "")
	require.NoError(t, err, "positive control: another approver decides")
	assert.Len(t, votes(t, pool, a.ID), 2)
}

func TestCoreRuleManagerDeny(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	pol := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	own := pending(t, svc, f, f.AdminID)
	a := pending(t, svc, f, f.MemberID)
	_, err := pool.Exec(bg, "DELETE FROM approval_policy WHERE id = $1", pol)
	require.NoError(t, err)
	_, err = svc.Decide(bg, f.Principal(f.AdminID), own.ID, false, "")
	assert.ErrorContains(t, err, "you cannot decide this request", "nor deny own request")
	assert.Empty(t, votes(t, pool, own.ID))
	got, err := svc.Decide(bg, f.Principal(f.AdminID), a.ID, false, "no policy")
	require.NoError(t, err)
	assert.Equal(t, access.StatusDenied, got.Status)
	assert.Equal(t, []voteRow{{f.AdminID, 0, "deny", "ui", "no policy"}}, votes(t, pool, a.ID))
}

func TestCoreRuleCommandAndPlan(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	c, err := svc.RequestCommandApproval(bg, commandInput(f))
	require.NoError(t, err)
	ch := listenOnce(t, pool, pgnotify.ApprovalDecided)
	_, err = svc.Decide(bg, f.Principal(f.OwnerID), c.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, f.InstanceID.String()+":"+c.ID.String(), <-ch)
	assert.Equal(t, []voteRow{{f.OwnerID, 0, "approve", "ui", ""}}, votes(t, pool, c.ID))
	assert.Equal(t, "command", eventData(t, pool, "access.request.approve", c.ID)[0]["kind"])

	e := newPlanEnv(t)
	plan := e.propose(t, 10*time.Minute, "web", "make deploy")
	out, err := e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), plan.ID, true, "go")
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, out.Status)
	assert.WithinDuration(t, time.Now().Add(10*time.Minute), out.ExpiresAt, 5*time.Second)
	assert.Equal(t, []voteRow{{e.f.OwnerID, 0, "approve", "ui", "go"}}, votes(t, e.pool, plan.ID))
	assert.Equal(t, "plan", eventData(t, e.pool, "access.request.approve", plan.ID)[0]["kind"])
}

func TestCoreRuleConcurrentVotes(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	for range 50 {
		a := pending(t, svc, f, f.MemberID)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, who := range []uuid.UUID{f.OwnerID, f.AdminID} {
			wg.Go(func() { _, errs[i] = svc.Decide(bg, f.Principal(who), a.ID, true, "") })
		}
		wg.Wait()
		ok := 0
		for _, err := range errs {
			if err == nil {
				ok++
			} else {
				require.ErrorContains(t, err, "request is not pending")
			}
		}
		require.Equal(t, 1, ok)
		require.Len(t, votes(t, pool, a.ID), 1)
		require.Len(t, grants(t, pool, a.ID), 1)
	}
}
