package access

import (
	"slices"

	"github.com/google/uuid"
)

// sponsorDecides reports whether the requester of a may decide it: only the
// sponsor of an agent, as an approver by policy, while no other member may
// and no policy asks for four eyes or has a module rule. It reads the
// current members and policies, so an approver who joins later takes over.
//
// Everybody who may decide on one resource of a, taken alone, counts as
// another approver: a request for more resources matches fewer policies, so
// judged as a whole it could leave out an approver of one of them. Support has no
// vote (hasVote), so it is not another approver.
func (e evaluator) sponsorDecides(a Approval) bool {
	r, ok := e.requester(a)
	if !ok || !r.Agent || len(a.approvers) > 0 {
		return false
	}
	ts, kind := e.targetsOf(a.ResourceID, a.Selector), a.Kind
	if kind == KindPlan {
		ts, kind = e.stepTargets(a.Steps), KindCommand
	}
	near := touching(e.policies, r, ts, a.BreakGlass)
	if len(ts) == 0 || slices.ContainsFunc(near, ApprovalPolicy.barsSponsor) {
		return false
	}
	others, ok := e.sponsorTerms(kind, near, r, ts, a.BreakGlass)
	if !ok {
		return false
	}
	for _, m := range e.members {
		if !m.Support && canDecide(a, others, m.approver) {
			return false
		}
	}
	return true
}

// sponsorTerms are the terms of ps, the policies touching ts, that name
// every approver of any one of ts; false unless r, the sponsor, is an
// approver of the whole access request, or of a command on each of ts.
func (e evaluator) sponsorTerms(kind ApprovalKind, ps []ApprovalPolicy, r requester, ts []target, breakGlass bool) (terms, bool) {
	all, _ := termsOf(kind, ps)
	size := len(ts)
	if kind == KindCommand {
		size = 1
	}
	for part := range slices.Chunk(ts, size) {
		t, matched := termsOf(kind, matchPolicies(ps, r, part, breakGlass))
		if !matched || !t.names(e.members[r.UserID].approver) {
			return terms{}, false
		}
		all.Admins = all.Admins || t.Admins // a command no policy governs
	}
	return all, true
}

// barsSponsor reports whether p keeps the sponsor of an agent from deciding
// its requests: by four eyes, or by a module rule, under which the
// requester never votes.
func (p ApprovalPolicy) barsSponsor() bool {
	return p.FourEyes || (p.Mode == ModeManual && p.Rule != "")
}

// stepTargets are the resources of steps, each once; none when one of them
// is gone.
func (e evaluator) stepTargets(steps []PlanStep) []target {
	var ids []uuid.UUID
	for _, p := range steps {
		if !slices.Contains(ids, p.ResourceID) {
			ids = append(ids, p.ResourceID)
		}
	}
	sel := Selector{ResourceIDs: ids}
	ts := slices.DeleteFunc(slices.Clone(e.targets), func(t target) bool { return !sel.matches(t) })
	if len(ts) != len(ids) {
		return nil
	}
	return ts
}

// open reports whether p takes requests of r; for break-glass only a
// break-glass policy does.
func (p ApprovalPolicy) open(r requester, breakGlass bool) bool {
	return (!breakGlass || p.BreakGlass) && p.Requesters.includes(r)
}

// touching keeps the policies that include r and cover at least one of ts:
// those matchPolicies finds for any of ts alone.
func touching(ps []ApprovalPolicy, r requester, ts []target, breakGlass bool) []ApprovalPolicy {
	var out []ApprovalPolicy
	for _, p := range ps {
		if p.open(r, breakGlass) && slices.ContainsFunc(ts, p.Selector.matches) {
			out = append(out, p)
		}
	}
	return out
}
