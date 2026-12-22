package access

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access/dbq"
)

// prodOf is a resource with env=prod, which the policies of pol cover.
func prodOf(id uuid.UUID) target {
	return target{ID: id, Labels: map[string]string{"env": "prod"}}
}

// agentsPol is a manual policy on resource id for all agents, decided by approvers.
func agentsPol(id uuid.UUID, fourEyes bool, approvers ...uuid.UUID) ApprovalPolicy {
	return pol("agents", ModeManual, func(p *ApprovalPolicy) {
		p.Selector = Selector{ResourceIDs: []uuid.UUID{id}}
		p.Requesters, p.Approvers, p.FourEyes = Subjects{AllAgents: true}, Subjects{Users: approvers}, fourEyes
	})
}

// sponsorEval is an organization of the owner u1, the sponsor, and others,
// with the resources r1 and r2.
func sponsorEval(ps []ApprovalPolicy, others ...approver) evaluator {
	e := evaluator{policies: ps, targets: []target{prodOf(r1), prodOf(r2)}, members: map[uuid.UUID]member{}}
	for _, who := range append(others, approver{UserID: u1, Role: "owner"}) {
		e.members[who.UserID] = member{approver: who}
	}
	return e
}

// TestSponsorDecides: the sponsor of an agent decides its request only as
// an approver, while no other member may (four eyes:
// TestFourEyesExcludesSponsor).
func TestSponsorDecides(t *testing.T) {
	run := uuid.New()
	cmd := Approval{Kind: KindCommand, RequesterID: u1, AgentRunID: &run, ResourceID: &r1}
	req := Approval{Kind: KindAccess, RequesterID: u1, AgentRunID: &run, ResourceID: &r1}
	added := cmd
	added.approvers = []stepUser{{UserID: u3}}
	addedPlan := Approval{Kind: KindPlan, RequesterID: u1, AgentRunID: &run, Steps: []PlanStep{{ResourceID: r1}}, approvers: added.approvers}
	lostStep := addedPlan
	lostStep.approvers, lostStep.Steps = nil, []PlanStep{{ResourceID: r1}, {ResourceID: uuid.New()}}
	person := cmd
	person.AgentRunID = nil
	gone := cmd
	gone.ResourceID = nil
	admin, bob := approver{UserID: u2, Role: "admin"}, approver{UserID: u2, Role: "member"}
	inTeam := approver{UserID: u2, Role: "member", TeamIDs: []uuid.UUID{t1}}
	teams := agentsPol(r1, false, u1)
	teams.Approvers.Teams = []uuid.UUID{t1}

	for name, c := range map[string]struct {
		a      Approval
		ps     []ApprovalPolicy
		others []approver
		want   bool
	}{
		"command, alone":                      {cmd, nil, nil, true},
		"command, a member who is no manager": {cmd, nil, []approver{bob}, true},
		"command, an admin":                   {cmd, nil, []approver{admin}, false},
		"access, alone":                       {req, []ApprovalPolicy{agentsPol(r1, false)}, nil, true},
		"access, an admin":                    {req, []ApprovalPolicy{agentsPol(r1, false)}, []approver{admin}, false},
		"named alone, an admin not named":     {cmd, []ApprovalPolicy{agentsPol(r1, false, u1)}, []approver{admin}, true},
		"named with another":                  {cmd, []ApprovalPolicy{agentsPol(r1, false, u1, u2)}, []approver{bob}, false},
		"named with one who left":             {cmd, []ApprovalPolicy{agentsPol(r1, false, u1, u2)}, nil, true},
		"named with a team of another":        {cmd, []ApprovalPolicy{teams}, []approver{inTeam}, false},
		"named with an empty team":            {cmd, []ApprovalPolicy{teams}, []approver{bob}, true},
		"not named":                           {cmd, []ApprovalPolicy{agentsPol(r1, false, u2)}, nil, false},
		"a module added an approver":          {added, nil, nil, false},
		"a module added one to a plan":        {addedPlan, nil, nil, false},
		"a step's resource deleted":           {lostStep, nil, nil, false},
		"own request of a person":             {person, nil, nil, false},
		"resource deleted":                    {gone, nil, nil, false},
	} {
		e := sponsorEval(c.ps, c.others...)
		assert.Equal(t, c.want, e.canDecide(c.a, u1), name)
	}
	assert.True(t, sponsorEval(nil, admin).canDecide(cmd, u2), "positive control: the admin decides")
	assert.True(t, sponsorEval(nil).canDecide(added, u3), "positive control: the added approver decides")
}

// TestSponsorDecidesEveryPart: putting resources together in one request
// takes no approver of one of them out of the way: the sponsor decides a
// plan or a request by labels only when alone on each resource.
func TestSponsorDecidesEveryPart(t *testing.T) {
	run := uuid.New()
	plan := Approval{Kind: KindPlan, RequesterID: u1, AgentRunID: &run, Steps: []PlanStep{{ResourceID: r1}, {ResourceID: r2}}}
	wide := Approval{Kind: KindAccess, RequesterID: u1, AgentRunID: &run, Selector: map[string]string{"env": "prod"}}
	prod := pol("prod", ModeManual, func(p *ApprovalPolicy) { p.Requesters = Subjects{AllAgents: true} })
	ruled := agentsPol(r1, false, u1)
	ruled.Rule = "chain"
	ruled2 := agentsPol(r1, false, u1)
	ruled2.Rule = "rota"
	bob := approver{UserID: u2, Role: "member"}
	for name, c := range map[string]struct {
		ps   []ApprovalPolicy
		want bool
	}{
		"alone on both":          {[]ApprovalPolicy{prod}, true},
		"bob may decide on r1":   {[]ApprovalPolicy{prod, agentsPol(r1, false, u2)}, false},
		"bob may decide on r2":   {[]ApprovalPolicy{prod, agentsPol(r2, false, u2)}, false},
		"four eyes on r1":        {[]ApprovalPolicy{prod, agentsPol(r1, true, u1)}, false},
		"a module rule on r1":    {[]ApprovalPolicy{prod, ruled}, false},
		"two rules on r1":        {[]ApprovalPolicy{prod, ruled, ruled2}, false},
		"named alone also on r1": {[]ApprovalPolicy{prod, agentsPol(r1, false, u1)}, true},
	} {
		e := sponsorEval(c.ps, bob)
		assert.Equal(t, c.want, e.canDecide(plan, u1), "plan: %s", name)
		assert.Equal(t, c.want, e.canDecide(wide, u1), "by labels: %s", name)
	}
	onR1 := []ApprovalPolicy{agentsPol(r1, false, u1)} // no policy on r2: owners and admins decide
	assert.True(t, sponsorEval(onR1, bob).canDecide(plan, u1))
	assert.False(t, sponsorEval(onR1, approver{UserID: u2, Role: "admin"}).canDecide(plan, u1), "an admin may decide on r2")
}

// BenchmarkSponsorDecides judges 200 requests of a lone sponsor's agent, the
// most a page of requests shows, in an organization of 500 resources, 500
// members and 50 policies: by labels over every resource, and plans of 50
// steps.
func BenchmarkSponsorDecides(b *testing.B) {
	run := uuid.New()
	e := evaluator{members: map[uuid.UUID]member{u1: {approver: approver{UserID: u1, Role: "owner"}}}}
	for range 50 {
		e.policies = append(e.policies, pol("agents", ModeManual, func(p *ApprovalPolicy) { p.Requesters = Subjects{AllAgents: true} }))
	}
	for range 500 {
		e.targets = append(e.targets, prodOf(uuid.New()))
		id := uuid.New()
		e.members[id] = member{approver: approver{UserID: id, Role: "member"}}
	}
	plan := Approval{Kind: KindPlan, RequesterID: u1, AgentRunID: &run}
	for i := range 50 {
		plan.Steps = append(plan.Steps, PlanStep{ResourceID: e.targets[i*10].ID})
	}
	for name, a := range map[string]Approval{
		"labels": {Kind: KindAccess, RequesterID: u1, AgentRunID: &run, Selector: map[string]string{"env": "prod"}},
		"plan":   plan,
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				for range 200 {
					require.True(b, e.canDecide(a, u1))
				}
			}
		})
	}
}

// brokenStore reads nothing, and fails to read what has an error.
type brokenStore struct {
	Store
	members, approvers error
}

func (brokenStore) ListApprovalPolicies(context.Context, uuid.UUID) ([]dbq.ListApprovalPoliciesRow, error) {
	return nil, nil
}

func (brokenStore) ListTargets(context.Context, uuid.UUID) ([]dbq.ListTargetsRow, error) {
	return nil, nil
}

func (b brokenStore) ListMembers(context.Context, uuid.UUID) ([]dbq.ListMembersRow, error) {
	return nil, b.members
}

func (brokenStore) ListVotes(context.Context, dbq.ListVotesParams) ([]dbq.ListVotesRow, error) {
	return nil, nil
}

func (b brokenStore) ListApproversOf(context.Context, dbq.ListApproversOfParams) ([]dbq.ListApproversOfRow, error) {
	return nil, b.approvers
}

// TestLoadFailsOnUnreadApprovers: an approval whose possible approvers
// cannot be read is not loaded, so a sponsor never looks alone.
func TestLoadFailsOnUnreadApprovers(t *testing.T) {
	boom := errors.New("boom")
	load := func(st brokenStore) error {
		_, _, err := (&Service{}).load(t.Context(), st, uuid.New(), dbq.Approval{Kind: string(KindCommand)})
		return err
	}
	require.NoError(t, load(brokenStore{}), "positive control")
	assert.ErrorIs(t, load(brokenStore{members: boom}), boom)
	assert.ErrorIs(t, load(brokenStore{approvers: boom}), boom)
}
