package access

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/principal"
)

// member is a member of the organization as an approval sees it. Support, a temporary
// member of the support of the installation, asks for access as the others do, but
// never decides (hasVote) and is told of no approval (membersWhere).
type member struct {
	approver
	Email, Login string
	Support      bool
}

// isManager reports whether role is owner or admin.
func isManager(role string) bool { return role == principal.RoleOwner || role == principal.RoleAdmin }

// evaluator holds what deciding on requests of one organization reads: its
// policies, resources with labels and members, loaded once per use case.
// ponytail: whole-organization reads; filter in SQL if organizations grow to many thousands of resources or members.
type evaluator struct {
	policies []ApprovalPolicy
	targets  []target
	names    map[uuid.UUID]string
	members  map[uuid.UUID]member
	// eligible asks the module rule of a whether user may vote; nil: no rules.
	eligible func(a Approval, user uuid.UUID) (bool, error)
}

func loadEvaluator(ctx context.Context, st *dbq.Queries, orgID uuid.UUID) (evaluator, error) {
	e := evaluator{names: map[uuid.UUID]string{}, members: map[uuid.UUID]member{}}
	prows, err := st.ListApprovalPolicies(ctx, orgID)
	if err != nil {
		return e, err
	}
	for _, r := range prows {
		p, err := toPolicy(r)
		if err != nil {
			return e, err
		}
		e.policies = append(e.policies, p)
	}
	trows, err := st.ListTargets(ctx, orgID)
	if err != nil {
		return e, err
	}
	for _, r := range trows {
		t := target{ID: r.ID}
		if err := json.Unmarshal(r.Labels, &t.Labels); err != nil {
			return e, fmt.Errorf("access: labels of %s: %w", r.ID, err)
		}
		e.targets = append(e.targets, t)
		e.names[r.ID] = r.Name
	}
	mrows, err := st.ListMembers(ctx, orgID)
	if err != nil {
		return e, err
	}
	for _, r := range mrows {
		e.members[r.UserID] = member{approver{UserID: r.UserID, TeamIDs: r.TeamIds, Role: r.Role}, r.Email, r.Login, r.Support}
	}
	return e, nil
}

// targetsOf returns the current resources of a: its resource, or every resource its selector matches.
func (e evaluator) targetsOf(resourceID *uuid.UUID, selector map[string]string) []target {
	sel := Selector{Labels: selector}
	if resourceID != nil {
		sel = Selector{ResourceIDs: []uuid.UUID{*resourceID}}
	}
	var out []target
	for _, t := range e.targets {
		if sel.matches(t) {
			out = append(out, t)
		}
	}
	return out
}

// requester is who asked for a: unknown users are no one.
func (e evaluator) requester(a Approval) (requester, bool) {
	m, ok := e.members[a.RequesterID]
	return requester{UserID: m.UserID, TeamIDs: m.TeamIDs, Agent: a.AgentRunID != nil}, ok
}

// matches are the current policies that govern a, by name; false for an unknown requester.
func (e evaluator) matches(a Approval) ([]ApprovalPolicy, bool) {
	r, ok := e.requester(a)
	if !ok {
		return nil, false
	}
	return matchPolicies(e.policies, r, e.targetsOf(a.ResourceID, a.Selector), a.BreakGlass), true
}

// terms are what the current policies demand of a; false when none matches an access request.
func (e evaluator) terms(a Approval) (terms, bool) {
	ms, ok := e.matches(a)
	if !ok {
		return terms{}, false
	}
	t, ok := termsOf(a.Kind, ms)
	if ok && e.bySupport(a) {
		t = t.byPerson()
	}
	return t, ok
}

// termsOf are the terms ms (in name order) set for one request of kind;
// false when there is none for an access request.
func termsOf(kind ApprovalKind, ms []ApprovalPolicy) (terms, bool) {
	if kind == KindCommand {
		return commandTerms(ms), true
	}
	if len(ms) == 0 {
		return terms{}, false
	}
	return combine(ms), true
}

// bySupport reports whether support, or an agent of it, asks for a. Such a request is
// decided by the vote of a person of the organization and by nothing else: no policy, no
// system vote, no break-glass.
func (e evaluator) bySupport(a Approval) bool { return e.members[a.RequesterID].Support }

// hasVote reports whether user is a permanent member: support has no vote, nor has
// who is no longer a member.
func (e evaluator) hasVote(user uuid.UUID) bool {
	m, ok := e.members[user]
	return ok && !m.Support
}

// canDecide reports whether user may decide a under the current policies; a
// plan only who may decide a command on the resource of every step. An
// approver a module added to the current step may too, the requester only as
// sponsorDecides allows. Under a module rule, ruleEligible decides. Who has no vote
// (hasVote) never may, and nobody may when the requester is no longer a member.
func (e evaluator) canDecide(a Approval, user uuid.UUID) bool {
	if _, asks := e.members[a.RequesterID]; !asks || !e.hasVote(user) {
		return false
	}
	if a.Rule != "" {
		ok, _ := e.ruleEligible(a, user)
		return ok
	}
	if user == a.RequesterID {
		return e.sponsorDecides(a)
	}
	if a.addedApprover(user, a.Step) {
		return true
	}
	if a.Kind == KindPlan {
		return e.canDecidePlan(a, user)
	}
	who, ok := e.members[user]
	t, matched := e.terms(a)
	return ok && matched && canDecide(a, t, who.approver)
}

// visible reports whether user sees a: the requester, a possible approver,
// an approver a module added to any step, a voter, an owner or an admin.
func (e evaluator) visible(a Approval, user uuid.UUID) bool {
	return user == a.RequesterID || isManager(e.members[user].Role) || e.canDecide(a, user) ||
		a.addedApprover(user, -1) || a.voted(user)
}

// membersWhere returns the members keep accepts, by user id, never support: they
// are who may decide or whom to tell.
func (e evaluator) membersWhere(keep func(member) bool) []member {
	var out []member
	for _, m := range e.members {
		if !m.Support && keep(m) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(x, y member) int { return slices.Compare(x.UserID[:], y.UserID[:]) })
	return out
}

// approvers are the members who may decide a, new and with terms t: the
// approvers by policy, or a sponsor who decides alone.
func (e evaluator) approvers(a Approval, t terms) []member {
	return e.membersWhere(func(m member) bool {
		return canDecide(a, t, m.approver) || (m.UserID == a.RequesterID && e.sponsorDecides(a))
	})
}
