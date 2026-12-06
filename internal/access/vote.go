package access

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// Refusals of a vote, with the texts clients read.
var (
	errNotFound     = fmt.Errorf("request not found: %w", apperr.ErrNotFound)
	errCannotDecide = denied("you cannot decide this request")
	errNotPending   = failed("request is not pending")
	errExpired      = failed("request expired")
	errAlreadyVoted = failed("you have already voted on this request")
)

// voteInput is one vote: approve or deny, its comment and where it came from.
type voteInput struct {
	Approve      bool
	Comment, Via string
}

// vote records the vote of user on approval id and decides the approval by
// the core rule: the first vote decides. It holds the approval row from
// the first statement to the end of tx, so concurrent votes run one by one.
func (s *Service) vote(ctx context.Context, st Store, tx pgx.Tx, orgID, user, id uuid.UUID, in voteInput, set Settings) (Approval, error) {
	a, e, ts, err := lockDecidable(ctx, st, orgID, user, id, in.Approve)
	if err != nil {
		return Approval{}, err
	}
	n, err := st.InsertVote(ctx, dbq.InsertVoteParams{ApprovalID: id, OrgID: orgID, Step: int32(a.Step), UserID: user, //nolint:gosec // step >= 0 by CHECK, far below 2^31
		Decision: decision(in.Approve), Comment: in.Comment, Via: in.Via})
	if err != nil {
		return Approval{}, err
	}
	if n == 0 {
		return Approval{}, errAlreadyVoted
	}
	arg, err := decisionArg(&a, e, set, user, in)
	if err != nil {
		return Approval{}, err
	}
	out, err := decide(ctx, st, arg)
	if err != nil {
		return Approval{}, err
	}
	out.Steps = a.Steps
	data := map[string]any{"kind": a.Kind, "comment": in.Comment, "via": in.Via, "step": a.Step, "result": out.Status}
	if err := audit(ctx, tx, orgID, user, "access.request."+decision(in.Approve), "approval", id, data); err != nil {
		return Approval{}, err
	}
	return out, s.announce(ctx, st, tx, e, a, out, ts, in.Approve, in.Comment)
}

// lockDecidable locks approval id and refuses, in this order, a user who
// does not see it, an approval of no resource, a user who may not decide
// it, and an approval that is decided or past a deadline.
func lockDecidable(ctx context.Context, st Store, orgID, user, id uuid.UUID, approve bool) (Approval, evaluator, []target, error) {
	row, err := st.LockApproval(ctx, dbq.LockApprovalParams{ID: id, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, evaluator{}, nil, errNotFound
	}
	if err != nil {
		return Approval{}, evaluator{}, nil, err
	}
	a, err := toApproval(row.Approval)
	if err == nil {
		err = attachSteps(ctx, st, orgID, []*Approval{&a})
	}
	if err == nil {
		err = attachVotes(ctx, st, orgID, []*Approval{&a})
	}
	if err != nil {
		return Approval{}, evaluator{}, nil, err
	}
	e, err := loadEvaluator(ctx, st, orgID)
	if err != nil {
		return Approval{}, evaluator{}, nil, err
	}
	if !e.visible(a, user) {
		return Approval{}, evaluator{}, nil, errNotFound
	}
	ts := e.targetsOf(a.ResourceID, a.Selector)
	if err := checkApproveTargets(a, ts, approve); err != nil {
		return Approval{}, evaluator{}, nil, err
	}
	if !mayDecide(e, a, user, approve) {
		return Approval{}, evaluator{}, nil, errCannotDecide
	}
	return a, e, ts, pendingError(row)
}

// pendingError refuses an approval that is decided or past its deadline or
// the deadline of its step, both in database time.
func pendingError(row dbq.LockApprovalRow) error {
	switch status := row.Approval.Status; {
	case status == StatusExpired || (status == StatusPending && (row.Overdue || row.StepOverdue)):
		return errExpired
	case status != StatusPending:
		return errNotPending
	}
	return nil
}

func decision(approve bool) string {
	if approve {
		return sdk.VoteApprove
	}
	return sdk.VoteDeny
}

// attachVotes loads the votes and the enabled added approvers of as.
func attachVotes(ctx context.Context, st Store, orgID uuid.UUID, as []*Approval) error {
	byID := make(map[uuid.UUID]*Approval, len(as))
	ids := make([]uuid.UUID, 0, len(as))
	for _, a := range as {
		byID[a.ID] = a
		ids = append(ids, a.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	votes, err := st.ListVotes(ctx, dbq.ListVotesParams{OrgID: orgID, ApprovalIds: ids})
	if err != nil {
		return err
	}
	for _, v := range votes {
		a := byID[v.ApprovalID]
		a.Votes = append(a.Votes, Vote{UserID: v.UserID, Login: v.Login, Step: int(v.Step), Decision: v.Decision, Via: v.Via,
			Comment: v.Comment, CreatedAt: v.CreatedAt})
	}
	approvers, err := st.ListApproversOf(ctx, dbq.ListApproversOfParams{OrgID: orgID, ApprovalIds: ids})
	for _, r := range approvers {
		a := byID[r.ApprovalID]
		a.approvers = append(a.approvers, stepUser{UserID: r.UserID, Step: int(r.Step)})
	}
	return err
}

// voted reports whether user voted on a.
func (a Approval) voted(user uuid.UUID) bool {
	return slices.ContainsFunc(a.Votes, func(v Vote) bool { return v.UserID == user })
}

// addedApprover reports whether a module added user to step of a; step < 0
// means any step.
func (a Approval) addedApprover(user uuid.UUID, step int) bool {
	return slices.ContainsFunc(a.approvers, func(s stepUser) bool { return s.UserID == user && (step < 0 || s.Step == step) })
}
