package access

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
)

// evaluator loads the evaluator of orgID that asks the module rules of s
// who may vote.
func (s *Service) evaluator(ctx context.Context, st *dbq.Queries, orgID uuid.UUID) (evaluator, error) {
	e, err := loadEvaluator(ctx, st, orgID)
	e.eligible = func(a Approval, user uuid.UUID) (bool, error) {
		r, ok := s.Rule(ctx, orgID, a.Rule)
		if !ok {
			return false, ErrRuleUnavailable
		}
		return safeEligible(ctx, r, a, user)
	}
	return e, err
}

// ruleEligible reports whether user, who has a vote (hasVote), may vote on the current step of a under
// its module rule: never the requester (an agent's sponsor), always an
// approver a module added to the step, else whom the rule finds eligible. Nobody may
// when the requester is no longer a member, as under the core rule.
func (e evaluator) ruleEligible(a Approval, user uuid.UUID) (bool, error) {
	if _, asks := e.members[a.RequesterID]; !asks || user == a.RequesterID {
		return false, nil
	}
	if a.addedApprover(user, a.Step) {
		return true, nil
	}
	if e.eligible == nil {
		return false, ErrRuleUnavailable
	}
	return e.eligible(a, user)
}

// ruleOf picks the module rule of the policies that govern a (a plan: every
// step) and the policy it comes from.
func (e evaluator) ruleOf(a Approval) (string, uuid.UUID, error) {
	ms, _ := e.matches(a)
	if a.Kind == KindPlan {
		for _, p := range a.Steps {
			step, _ := e.matches(stepApproval(a, p))
			ms = append(ms, step...)
		}
		slices.SortStableFunc(ms, func(x, y ApprovalPolicy) int { return strings.Compare(x.Name, y.Name) })
	}
	return pickRule(ms)
}

// storePending stores a as pending, waiting at most ttl, and returns whom to
// mail: under the module rule of its policies those the rule names, else
// to, its approvers by policy. The caller refuses it when no one can
// approve it once the hooks ran (started).
func (s *Service) storePending(ctx context.Context, st *dbq.Queries, tx pgx.Tx, e evaluator, a *Approval, to []member, ttl time.Duration) ([]member, error) {
	rule, policyID, err := e.ruleOf(*a)
	if err != nil {
		return nil, err
	}
	if rule != "" {
		return s.createRuled(ctx, st, tx, e, a, rule, policyID, ttl)
	}
	stored, err := insert(ctx, st, *a, StatusPending, ttl)
	if err != nil {
		return nil, err
	}
	*a = stored
	return to, nil
}

// createRuled stores a under module rule of policyID: the policy's snapshot
// taken now, then a first evaluation without votes, which must leave a
// pending.
func (s *Service) createRuled(ctx context.Context, st *dbq.Queries, tx pgx.Tx, e evaluator, a *Approval, rule string, policyID uuid.UUID,
	ttl time.Duration) ([]member, error) {
	r, ok := s.Rule(ctx, a.OrgID, rule)
	if !ok {
		return nil, ErrRuleUnavailable
	}
	snap, err := safeSnapshot(ctx, r, tx, a.OrgID, policyID)
	if err != nil {
		return nil, err
	}
	a.PolicyID = &policyID
	stored, err := insert(ctx, st, *a, StatusPending, ttl)
	if err != nil {
		return nil, err
	}
	stored.Rule, stored.RuleSnapshot = rule, snap
	ev, err := safeEvaluate(ctx, r, stored, nil, stored.CreatedAt)
	if err != nil {
		return nil, ruleFailed(ctx, rule, err)
	}
	if ev.Status != StatusPending {
		return nil, errNoApprover
	}
	stored.Step, stored.StepDeadline = ev.Step, deadline(ev.StepDeadline)
	if err := st.SetApprovalRule(ctx, dbq.SetApprovalRuleParams{ID: stored.ID, OrgID: stored.OrgID, Rule: &rule, RuleSnapshot: snap,
		Step: int32(ev.Step), StepDeadline: stored.StepDeadline}); err != nil { //nolint:gosec // a step is far below 2^31
		return nil, err
	}
	*a = stored
	return e.notified(stored, ev.Notify), nil
}

// notified are the enabled members among ids a rule names, but the requester of a.
func (e evaluator) notified(a Approval, ids []uuid.UUID) []member {
	return e.membersWhere(func(m member) bool { return m.UserID != a.RequesterID && slices.Contains(ids, m.UserID) })
}
