package access

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// Refusals of module approval rules.
var (
	// ErrRuleUnavailable: the rule of a policy is not registered or its
	// license does not let it run; the request is neither created nor
	// approved.
	ErrRuleUnavailable = fmt.Errorf("approval rule unavailable: %w", apperr.ErrFailedPrecondition)
	errRuleConflict    = fmt.Errorf("conflicting approval rules: %w", apperr.ErrFailedPrecondition)
	errRuleFailed      = fmt.Errorf("approval rule failed: %w", apperr.ErrFailedPrecondition)
)

// maxSnapshot caps the JSON a rule keeps of its policy per approval.
const maxSnapshot = 64 << 10

// ruleStatuses are the statuses Evaluate may answer.
var ruleStatuses = []string{StatusPending, StatusApproved, StatusDenied, StatusExpired}

// contained runs fn of the module part name and turns its panic into an error.
func contained[T any](name string, fn func() (T, error)) (out T, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%s panicked: %v", name, p)
		}
	}()
	return fn()
}

// ruleFailed logs why rule failed and returns errRuleFailed: the module's
// error never reaches the caller. A request context that ended is returned
// as it is: the rule did not fail.
func ruleFailed(ctx context.Context, rule string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	slog.ErrorContext(ctx, "approval rule failed", "rule", rule, "err", err)
	return errRuleFailed
}

// safeSnapshot is r.Snapshot of policyID: valid JSON of at most maxSnapshot
// bytes, else errRuleFailed.
func safeSnapshot(ctx context.Context, r sdk.ApprovalRule, tx pgx.Tx, orgID, policyID uuid.UUID) (json.RawMessage, error) {
	snap, err := contained(r.Name(), func() (json.RawMessage, error) { return r.Snapshot(ctx, tx, orgID, policyID) })
	if err == nil && (len(snap) > maxSnapshot || !json.Valid(snap)) {
		err = fmt.Errorf("snapshot of %d bytes is not valid JSON of at most %d", len(snap), maxSnapshot)
	}
	if err != nil {
		return nil, ruleFailed(ctx, r.Name(), err)
	}
	return snap, nil
}

// safeEvaluate is r.Evaluate of a, contained: a panic, an unknown status
// or a step before the current one is an error.
func safeEvaluate(ctx context.Context, r sdk.ApprovalRule, a Approval, votes []Vote, now time.Time) (sdk.Evaluation, error) {
	ev, err := contained(r.Name(), func() (sdk.Evaluation, error) { return r.Evaluate(ctx, a.sdk(), a.RuleSnapshot, sdkVotes(votes), now) })
	switch {
	case err != nil:
	case !slices.Contains(ruleStatuses, ev.Status):
		err = fmt.Errorf("unknown status %q", ev.Status)
	case ev.Step < a.Step:
		err = fmt.Errorf("step %d before the current step %d", ev.Step, a.Step)
	}
	return ev, err
}

// safeEligible is r.Eligible of user on a, contained; an error is
// errRuleFailed.
func safeEligible(ctx context.Context, r sdk.ApprovalRule, a Approval, user uuid.UUID) (bool, error) {
	ok, err := contained(r.Name(), func() (bool, error) { return r.Eligible(ctx, a.sdk(), a.RuleSnapshot, user) })
	if err != nil {
		return false, ruleFailed(ctx, r.Name(), err)
	}
	return ok, nil
}

// sdk is a as rules and hooks see it.
func (a Approval) sdk() sdk.Approval {
	out := sdk.Approval{ID: a.ID, OrgID: a.OrgID, RequesterUserID: a.RequesterID, AgentRunID: a.AgentRunID, PolicyID: a.PolicyID,
		ResourceID: a.ResourceID, Kind: string(a.Kind), Status: a.Status, Step: a.Step, CreatedAt: a.CreatedAt, ExpiresAt: a.ExpiresAt,
		Ticket: a.Ticket, Reason: a.Reason, Title: a.view.title, URL: a.view.url, PolicyIDs: a.view.policyIDs, GrantsUntil: a.view.grantsUntil,
		BreakGlass: a.BreakGlass, Risk: a.Risk}
	if a.StepDeadline != nil {
		out.StepDeadline = *a.StepDeadline
	}
	return out
}

func sdkVotes(vs []Vote) []sdk.Vote {
	out := make([]sdk.Vote, len(vs))
	for i, v := range vs {
		out[i] = sdk.Vote{UserID: v.UserID, Step: v.Step, Decision: v.Decision, Via: v.Via, Comment: v.Comment, At: v.CreatedAt}
	}
	return out
}

// deadline is t as a step deadline: zero is none.
func deadline(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
