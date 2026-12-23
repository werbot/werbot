package access

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/sdk"
)

// Refusals of a vote, with the texts clients read.
var (
	errNotFound     = fmt.Errorf("request not found: %w", apperr.ErrNotFound)
	errCannotDecide = denied("you cannot decide this request")
	errNotPending   = failed("request is not pending")
	errExpired      = failed("request expired")
	errAlreadyVoted = failed("you have already voted on this request")
	errChatDisabled = denied("chat approval is disabled by policy")
)

// voteInput is one vote: approve or deny, its comment, where it came from,
// whether a module cast it (Auto: it decides as the system) and whether it
// came through an approval channel (Chat: it needs chat approval).
type voteInput struct {
	Approve      bool
	Comment, Via string
	Auto, Chat   bool
}

// locked is an approval a vote holds: with its evaluator, current targets
// and the database time.
type locked struct {
	a   Approval
	e   evaluator
	ts  []target
	now time.Time
}

// vote records the vote of user on approval id and decides the approval by
// its rule: the core rule lets the first vote decide, a module rule
// evaluates the votes so far. It holds the organization, which must be active,
// and the approval row to the end of tx, so concurrent votes run one by one.
func (s *Service) vote(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID, user, id uuid.UUID, in voteInput, set Settings) (Approval, error) {
	if err := orgstate.RequireActive(ctx, tx, orgID); err != nil {
		return Approval{}, err
	}
	l, err := s.lockDecidable(ctx, st, orgID, user, id, in)
	if err != nil {
		return Approval{}, err
	}
	n, err := st.InsertVote(ctx, dbq.InsertVoteParams{ApprovalID: id, OrgID: orgID, Step: int32(l.a.Step), UserID: user, //nolint:gosec // step >= 0 by CHECK, far below 2^31
		Decision: decision(in.Approve), Comment: in.Comment, Via: in.Via})
	if err != nil {
		return Approval{}, err
	}
	if n == 0 {
		return Approval{}, errAlreadyVoted
	}
	v, err := s.judge(ctx, l.e, l.a, user, in, l.now)
	if err != nil {
		return Approval{}, err
	}
	by, actor := &user, "user"
	if in.Auto {
		by, actor = nil, "system"
	}
	out, err := s.apply(ctx, st, tx, &l, by, in.Comment, v, set)
	if err != nil {
		return Approval{}, err
	}
	data := map[string]any{"kind": l.a.Kind, "comment": in.Comment, "via": in.Via, "step": l.a.Step, "result": out.Status}
	if v.RuleError {
		data["rule_error"] = true
	}
	if err := auditAs(ctx, tx, orgID, actor, by, "access.request."+decision(in.Approve), "approval", id, data); err != nil {
		return Approval{}, err
	}
	return out, s.tell(ctx, st, tx, l, out, v)
}

// lockDecidable locks approval id and refuses, in this order, a user who
// does not see it, an approval of no resource, a user who may not cast in,
// and an approval that is decided or past a deadline.
func (s *Service) lockDecidable(ctx context.Context, st *dbq.Queries, orgID, user, id uuid.UUID, in voteInput) (locked, error) {
	row, err := st.LockApproval(ctx, dbq.LockApprovalParams{ID: id, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return locked{}, errNotFound
	}
	if err != nil {
		return locked{}, err
	}
	a, e, err := s.loadVisible(ctx, st, orgID, user, row.Approval)
	if err != nil {
		return locked{}, err
	}
	ts := e.targetsOf(a.ResourceID, a.Selector)
	if err := checkApproveTargets(a, ts, in.Approve); err != nil {
		return locked{}, err
	}
	if err := mayVote(e, a, user, in); err != nil {
		return locked{}, err
	}
	return locked{a: a, e: e, ts: ts, now: row.Now}, pendingError(row)
}

// loadVisible is load for user: a user who does not see the approval gets
// errNotFound.
func (s *Service) loadVisible(ctx context.Context, st *dbq.Queries, orgID, user uuid.UUID, row dbq.Approval) (Approval, evaluator, error) {
	a, e, err := s.load(ctx, st, orgID, row)
	if err == nil && !e.visible(a, user) {
		return Approval{}, evaluator{}, errNotFound
	}
	return a, e, err
}

// load completes row with its plan steps, votes and added approvers and
// loads the evaluator of orgID.
func (s *Service) load(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, row dbq.Approval) (Approval, evaluator, error) {
	a, err := toApproval(row)
	if err == nil {
		err = attachSteps(ctx, st, orgID, []*Approval{&a})
	}
	if err == nil {
		err = attachVotes(ctx, st, orgID, []*Approval{&a})
	}
	if err != nil {
		return Approval{}, evaluator{}, err
	}
	e, err := s.evaluator(ctx, st, orgID)
	return a, e, err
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
func attachVotes(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, as []*Approval) error {
	if len(as) == 0 {
		return nil
	}
	byID := make(map[uuid.UUID]*Approval, len(as))
	for _, a := range as {
		byID[a.ID] = a
	}
	ids := slices.Collect(maps.Keys(byID))
	votes, err := st.ListVotes(ctx, dbq.ListVotesParams{OrgID: orgID, ApprovalIds: ids})
	if err != nil {
		return err
	}
	for _, v := range votes {
		a := byID[v.ApprovalID]
		a.Votes = append(a.Votes, toVote(v))
	}
	approvers, err := st.ListApproversOf(ctx, dbq.ListApproversOfParams{OrgID: orgID, ApprovalIds: ids})
	for _, r := range approvers {
		a := byID[r.ApprovalID]
		a.approvers = append(a.approvers, stepUser{UserID: r.UserID, Step: int(r.Step)})
	}
	return err
}

func toVote(v dbq.ListVotesRow) Vote {
	return Vote{UserID: v.UserID, Login: v.Login, Step: int(v.Step), Decision: v.Decision, Via: v.Via, Comment: v.Comment, CreatedAt: v.CreatedAt}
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
