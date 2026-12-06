package access

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/sdk"
)

// verdict is what a vote leads to: the status of the approval, the step and
// its deadline while pending, whom to notify of a new step, and whether the
// rule failed (then the approval is denied).
type verdict struct {
	Status    string
	Step      int
	Deadline  *time.Time
	Notify    []uuid.UUID
	RuleError bool
}

// judge decides a after the vote of user. The core rule, and a deny of an
// owner or admin under any rule, decide at once; a module rule evaluates
// every vote of a at the database time now. An unavailable rule refuses an
// approve and lets a deny decide.
func (s *Service) judge(ctx context.Context, st Store, e evaluator, a Approval, user uuid.UUID, approve bool, now time.Time) (verdict, error) {
	if a.Rule == "" || (!approve && isManager(e.members[user].Role)) {
		return verdict{Status: decided(approve)}, nil
	}
	r, ok := s.Rule(a.Rule)
	if !ok {
		if approve {
			return verdict{}, ErrRuleUnavailable
		}
		return verdict{Status: StatusDenied}, nil
	}
	return evaluateVotes(ctx, st, r, a, approve, now)
}

// evaluateVotes asks r about every vote of a; a failed rule, or an
// approved answer to a deny, denies.
func evaluateVotes(ctx context.Context, st Store, r sdk.ApprovalRule, a Approval, approve bool, now time.Time) (verdict, error) {
	rows, err := st.ListVotes(ctx, dbq.ListVotesParams{OrgID: a.OrgID, ApprovalIds: []uuid.UUID{a.ID}})
	if err != nil {
		return verdict{}, err
	}
	votes := make([]Vote, len(rows))
	for i, row := range rows {
		votes[i] = toVote(row)
	}
	ev, err := safeEvaluate(ctx, r, a, votes, now)
	if err == nil && !approve && ev.Status == StatusApproved {
		err = errApprovedOnDeny
	}
	if err != nil { // an ended request context is not logged; the next write fails with it
		_ = ruleFailed(ctx, a.Rule, err)
		return verdict{Status: StatusDenied, RuleError: true}, nil
	}
	return verdict{Status: ev.Status, Step: ev.Step, Deadline: deadline(ev.StepDeadline), Notify: ev.Notify}, nil
}

// errApprovedOnDeny: a rule answered approved to a deny.
var errApprovedOnDeny = errors.New("approved after a deny")

func decided(approve bool) string {
	if approve {
		return StatusApproved
	}
	return StatusDenied
}

// apply carries out v on the locked approval after a vote: a next step, an
// expiry or a decision by by (nil: the system; an approved access request
// gets its grant duration in l.a).
func (s *Service) apply(ctx context.Context, st Store, tx pgx.Tx, l *locked, by *uuid.UUID, comment string, v verdict, set Settings) (Approval, error) {
	a := l.a
	switch v.Status {
	case StatusPending:
		a.Step, a.StepDeadline = v.Step, v.Deadline
		return a, st.SetApprovalStep(ctx, dbq.SetApprovalStepParams{ID: a.ID, OrgID: a.OrgID, Step: int32(v.Step), //nolint:gosec // a step is far below 2^31
			StepDeadline: v.Deadline})
	case StatusExpired:
		return s.expireStep(ctx, st, tx, a)
	}
	decidedBy := by
	if v.RuleError {
		decidedBy, comment = nil, "approval rule failed"
	}
	arg, err := decisionArg(&l.a, l.e, set, v.Status, decidedBy, comment)
	if err != nil {
		return Approval{}, err
	}
	out, err := decide(ctx, st, arg)
	out.Steps = a.Steps
	return out, err
}

// expireStep expires a as the approval.expire job would.
func (s *Service) expireStep(ctx context.Context, st Store, tx pgx.Tx, a Approval) (Approval, error) {
	row, err := st.ExpireApproval(ctx, dbq.ExpireApprovalParams{ID: a.ID, OrgID: a.OrgID})
	if err != nil {
		return Approval{}, err
	}
	if err := auditAs(ctx, tx, a.OrgID, "system", nil, "approval.expire", "approval", a.ID,
		map[string]any{"kind": a.Kind, "step": a.Step}); err != nil {
		return Approval{}, err
	}
	return toApproval(row)
}

// tell announces out after a vote: a new step mails whom v notifies; a
// decision grants, mails or sends NOTIFY; an expiry mails the requester of
// an access request, like the job.
func (s *Service) tell(ctx context.Context, st Store, tx pgx.Tx, l locked, out Approval, v verdict) error {
	switch {
	case out.Status == StatusPending && out.Step == l.a.Step:
		return nil
	case out.Status == StatusPending:
		return s.mail(ctx, tx, l.e.notified(out, v.Notify), "access_request", s.pendingMail(l.e, out))
	case out.Status == StatusExpired && l.a.Kind != KindAccess:
		return nil
	}
	return s.announce(ctx, st, tx, l.e, l.a, out, l.ts, out.Status == StatusApproved, out.Comment)
}

// pendingMail is the access_request email of a.
func (s *Service) pendingMail(e evaluator, a Approval) map[string]string {
	if a.Kind == KindPlan {
		return s.planMail(e, a)
	}
	return s.requestMail(e, a, a.Duration)
}
