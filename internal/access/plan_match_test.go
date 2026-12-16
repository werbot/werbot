package access_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestPlanStepMatch: a command of the run that equals a step needing an
// approval of an approved, unexpired plan (same resource, same text) is
// approved by the plan and stores nothing. Anything else asks a new command
// approval: another text, resource or run, a step the policy denied, a
// denied or an expired plan.
func TestPlanStepMatch(t *testing.T) {
	e := newPlanEnv(t)
	other := dbtest.Resource(t, e.pool, e.f.OrgID, "db", nil)
	plan := e.approved(t, "web", "systemctl restart nginx", "web", "rm -rf /", "web", "ls")
	before := approvals(t, e.pool)

	got, err := e.svc.RequestCommandApproval(bg, e.command(e.f.ResourceID, "systemctl restart nginx"))
	require.NoError(t, err)
	assert.Equal(t, plan.ID, got.ID)
	assert.Equal(t, access.KindPlan, got.Kind)
	assert.Equal(t, access.StatusApproved, got.Status)
	assert.Equal(t, before, approvals(t, e.pool), "no new approval")

	fresh := func(in access.CommandApprovalInput, why string) {
		t.Helper()
		a, err := e.svc.RequestCommandApproval(bg, in)
		require.NoError(t, err, why)
		assert.NotEqual(t, plan.ID, a.ID, why)
		assert.Equal(t, access.KindCommand, a.Kind, why)
		assert.Equal(t, access.StatusPending, a.Status, why)
	}
	fresh(e.command(e.f.ResourceID, "systemctl restart nginx "), "another text")
	fresh(e.command(other, "systemctl restart nginx"), "another resource")
	fresh(e.command(e.f.ResourceID, "rm -rf /"), "a step the policy denied")
	fresh(e.command(e.f.ResourceID, "ls"), "an allowed step is not the plan's to approve")
	otherRun, _ := e.agentRun(t, e.f.MemberID, "other")
	in := e.command(e.f.ResourceID, "systemctl restart nginx")
	in.AgentRunID = &otherRun
	fresh(in, "another run")
	person := e.command(e.f.ResourceID, "systemctl restart nginx")
	person.AgentRunID = nil
	fresh(person, "a person's session")

	_, err = e.pool.Exec(bg, "UPDATE approval SET expires_at = now() - interval '1 second' WHERE id = $1", plan.ID)
	require.NoError(t, err)
	fresh(e.command(e.f.ResourceID, "systemctl restart nginx"), "an expired plan")

	denied := e.propose(t, 0, "web", "make deploy")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), denied.ID, false, "")
	require.NoError(t, err)
	fresh(e.command(e.f.ResourceID, "make deploy"), "a denied plan")
	pending := e.propose(t, 0, "web", "make clean")
	fresh(e.command(e.f.ResourceID, "make clean"), "a pending plan")
	assert.Equal(t, access.StatusPending, status(t, e.pool, pending.ID))
}

// TestPlanApproveExpiry: an approved plan lasts its ttl, never past its run;
// the approval is audited with kind plan, grants nothing and sends no NOTIFY
// and no mail.
func TestPlanApproveExpiry(t *testing.T) {
	e := newPlanEnv(t)
	_, err := e.pool.Exec(bg, "UPDATE agent_run SET expires_at = now() + interval '20 minutes' WHERE id = $1", e.run)
	require.NoError(t, err)
	var runEnd time.Time
	require.NoError(t, e.pool.QueryRow(bg, "SELECT expires_at FROM agent_run WHERE id = $1", e.run).Scan(&runEnd))
	notify := listenOnce(t, e.pool, "werbot_approval_decided")

	long := e.propose(t, 30*time.Minute, "web", "make deploy")
	out, err := e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), long.ID, true, "ok")
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, out.Status)
	assert.WithinDuration(t, runEnd, out.ExpiresAt, time.Millisecond, "ttl 30m, the run ends in 20m")

	short := e.propose(t, 10*time.Minute, "web", "make clean")
	out, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), short.ID, true, "")
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(10*time.Minute), out.ExpiresAt, 5*time.Second)

	assert.Equal(t, []map[string]any{{"kind": "plan", "comment": "ok", "via": "ui", "step": float64(0), "result": "approved"}}, eventData(t, e.pool, "access.request.approve", long.ID))
	assert.Empty(t, grants(t, e.pool, long.ID))
	assert.Empty(t, e.q.Of("access_decision"), "the agent reads the decision with run_status")
	select {
	case p, ok := <-notify:
		assert.False(t, ok, "no NOTIFY, got %q", p)
	case <-time.After(300 * time.Millisecond):
	}

	orphan := e.propose(t, 0, "web", "make orphan")
	_, err = e.pool.Exec(bg, "DELETE FROM agent_run WHERE id = $1", e.run)
	require.NoError(t, err)
	out, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), orphan.ID, true, "")
	require.NoError(t, err)
	assert.False(t, out.ExpiresAt.After(time.Now()), "a plan whose run is gone expires at once")

	_, live := e.agentRun(t, e.f.MemberID, "next")
	e.p = live
	denied := e.propose(t, 0, "web", "make test")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), denied.ID, false, "")
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"kind": "plan", "comment": "", "via": "ui", "step": float64(0), "result": "denied"}}, eventData(t, e.pool, "access.request.deny", denied.ID))
}

// TestPlanCovers: a plan covers a write only for a step needing an approval
// of the same plan, run, resource and SHA-256 while approved and unexpired.
// A command approval never passes here (coversWrite keeps those).
func TestPlanCovers(t *testing.T) {
	e := newPlanEnv(t)
	db := e.queryResource(t, "db")
	write := "UPDATE t SET a = 1 WHERE id = 1"
	plan := e.approved(t, "db", write, "db", "DELETE FROM t", "web", "ls")
	covers := func(planID, run, resource uuid.UUID, sum []byte) bool {
		t.Helper()
		ok, err := e.svc.PlanCovers(bg, e.f.OrgID, planID, run, resource, sum)
		require.NoError(t, err)
		return ok
	}
	assert.True(t, covers(plan.ID, e.run, db, textSum(canonical(write))))

	otherRun, _ := e.agentRun(t, e.f.MemberID, "other")
	assert.False(t, covers(plan.ID, otherRun, db, textSum(canonical(write))), "another run")
	assert.False(t, covers(plan.ID, e.run, db, textSum(write)), "the raw text is not the approval text")
	assert.False(t, covers(plan.ID, e.run, e.f.ResourceID, textSum(canonical(write))), "another resource")
	assert.False(t, covers(plan.ID, e.run, e.f.ResourceID, textSum("ls")), "an allowed step")
	ok, err := e.svc.PlanCovers(bg, uuid.New(), plan.ID, e.run, db, textSum(canonical(write)))
	require.NoError(t, err)
	assert.False(t, ok, "another organization")

	cmd := e.command(db, canonical(write))
	cmd.AgentRunID = &otherRun
	c, err := e.svc.RequestCommandApproval(bg, cmd)
	require.NoError(t, err)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), c.ID, true, "")
	require.NoError(t, err)
	assert.False(t, covers(c.ID, otherRun, db, textSum(canonical(write))), "a command approval")

	other := e.approved(t, "db", "DELETE FROM u")
	assert.False(t, covers(other.ID, e.run, db, textSum(canonical(write))), "a step of another plan")
	_, err = e.pool.Exec(bg, "UPDATE approval SET expires_at = now() - interval '1 second' WHERE id = $1", plan.ID)
	require.NoError(t, err)
	assert.False(t, covers(plan.ID, e.run, db, textSum(canonical(write))), "an expired plan")
}
