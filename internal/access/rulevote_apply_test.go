package access_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/pgnotify"
)

// TestRuleConcurrentVotes: two approvals needed, two approvers vote at
// once: the second vote counts the first, so the request is approved once.
func TestRuleConcurrentVotes(t *testing.T) {
	e := newRuleEnv(t)
	for range 20 {
		a := e.pending(t)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, who := range []uuid.UUID{e.f.AdminID, e.f.OtherMemberID} {
			wg.Go(func() { _, errs[i] = e.svc.Decide(bg, e.f.Principal(who), a.ID, true, "") })
		}
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		require.Equal(t, access.StatusApproved, status(t, e.pool, a.ID), "the later vote sees the earlier one")
		require.Len(t, votes(t, e.pool, a.ID), 2)
		require.Len(t, grants(t, e.pool, a.ID), 1)
	}
}

func TestRuleApprovedAppliesKind(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err)
	assert.Empty(t, grants(t, e.pool, a.ID), "one of two approvals")
	got, err := e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), a.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, got.Status)
	assert.Equal(t, &e.f.OtherMemberID, got.DecidedBy, "the last voter decides")
	g := grants(t, e.pool, a.ID)
	require.Len(t, g, 1)
	assert.WithinDuration(t, time.Now().Add(time.Hour), g[e.f.ResourceID], 5*time.Second)

	c, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	require.NoError(t, err)
	ch := listenOnce(t, e.pool, pgnotify.ApprovalDecided)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), c.ID, true, "")
	require.NoError(t, err)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OtherMemberID), c.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, e.f.InstanceID.String()+":"+c.ID.String(), <-ch)

	p := newPlanEnv(t)
	r := &testRule{name: "fake", notify: []uuid.UUID{p.f.AdminID, p.f.OwnerID}}
	p.svc.AddRule(r, (&atomic.Bool{}).Load)
	pol := p.f.ApprovalPolicy(t, p.pool, "plans", access.ModeManual, onResource(p.f.ResourceID), `{"all_agents": true}`, noOne)
	setPolicy(t, p.pool, pol, "rule = 'fake'")
	_, err = p.svc.ProposePlan(bg, p.p, access.PlanInput{Reason: "deploy", Steps: planSteps("web", "make deploy"), TTL: 10 * time.Minute})
	assert.ErrorContains(t, err, "approval rule unavailable", "a plan under a policy with an unavailable rule")
	p.svc.AddRule(&testRule{name: "plan", notify: r.notify}, func() bool { return true })
	setPolicy(t, p.pool, pol, "rule = 'plan'")
	plan := p.propose(t, 10*time.Minute, "web", "make deploy")
	assert.Equal(t, &pol, plan.PolicyID)
	_, err = p.svc.Decide(bg, p.f.Principal(p.f.AdminID), plan.ID, true, "")
	require.NoError(t, err)
	out, err := p.svc.Decide(bg, p.f.Principal(p.f.OwnerID), plan.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, out.Status)
	assert.WithinDuration(t, time.Now().Add(10*time.Minute), out.ExpiresAt, 5*time.Second, "the plan lasts its ttl")
	_, err = p.svc.Decide(bg, p.f.Principal(p.f.MemberID), plan.ID, true, "")
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "the sponsor never votes")
}
