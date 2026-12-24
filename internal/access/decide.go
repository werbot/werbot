package access

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// Decide votes to approve or deny a pending request under the current
// policies and resources; the core rule makes the first vote decide. An
// approved access request grants every resource it covers now; a decided
// command is announced to its gateway instance.
func (s *Service) Decide(ctx context.Context, p principal.Principal, id uuid.UUID, approve bool, comment string) (Approval, error) {
	comment, err := text("comment", comment)
	if err != nil {
		return Approval{}, err
	}
	set, err := s.settings.AccessSettings(ctx, p.OrgID)
	if err != nil {
		return Approval{}, err
	}
	var out Approval
	err = s.tx(ctx, p.OrgID, p.UserID, func(st *dbq.Queries, tx pgx.Tx) (err error) {
		out, err = s.vote(ctx, st, tx, p.OrgID, p.UserID, id, voteInput{Approve: approve, Comment: comment, Via: sdk.ViaUI}, set)
		return err
	})
	if err != nil {
		return Approval{}, err
	}
	return out, nil
}

// checkApproveTargets refuses to approve an access request that covers no resource.
func checkApproveTargets(a Approval, ts []target, approve bool) error {
	if !approve || a.Kind != KindAccess || len(ts) > 0 {
		return nil
	}
	if len(a.Selector) == 0 { // the resource was deleted: resource_id is NULL
		return fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	return invalid("no resources match selector")
}

// mayDecide refuses uid who may not decide a. Owner and admin may deny any
// request but their own, even with no matching policy or outside a module
// rule. Under a module rule an unavailable or failing rule refuses too.
func mayDecide(e evaluator, a Approval, uid uuid.UUID, approve bool) error {
	if !approve && isManager(e.members[uid].Role) && uid != a.RequesterID {
		return nil
	}
	ok, err := e.canDecide(a, uid), error(nil)
	if a.Rule != "" {
		ok, err = e.ruleEligible(a, uid)
	}
	if err == nil && !ok {
		err = errCannotDecide
	}
	return err
}

// mayVote refuses user who may not cast in on a: who has no vote (hasVote) always,
// a module's vote, whoever it names, unless the requester is a permanent member (support
// is not, nor is it a member once its access has expired), a vote through
// a channel unless the policies allow chat approval of a, then a module's vote for the
// requester only as onCallSelf allows, any other vote as mayDecide.
func mayVote(e evaluator, a Approval, user uuid.UUID, in voteInput) error {
	if !e.hasVote(user) || (in.Auto && !e.hasVote(a.RequesterID)) {
		return errCannotDecide
	}
	if in.Chat && !chatApprove(e, a) {
		return errChatDisabled
	}
	if in.Auto && user == a.RequesterID {
		return onCallSelf(e, a, in.Via)
	}
	return mayDecide(e, a, user, in.Approve)
}

// onCallSelf refuses a module's vote for the requester of a unless it comes
// from on-call, a is a human access request under the core rule and
// policies govern it (so the requester is an enabled member), none asking
// for four eyes.
func onCallSelf(e evaluator, a Approval, via string) error {
	t, matched := e.terms(a)
	if via != sdk.ViaOnCall || a.Kind != KindAccess || a.AgentRunID != nil || a.Rule != "" || !matched || t.FourEyes {
		return errCannotDecide
	}
	return nil
}

// decisionArg returns the guarded update that decides a with status. An
// approved access request gets its grant duration; a plan lasts its
// duration, never past its run (DecideApproval).
func decisionArg(a *Approval, e evaluator, set Settings, status string, decidedBy *uuid.UUID, comment string) (dbq.DecideApprovalParams, error) {
	arg := dbq.DecideApprovalParams{Status: status, DecidedBy: decidedBy, Comment: comment, ID: a.ID, OrgID: a.OrgID}
	if status != StatusApproved {
		return arg, nil
	}
	if a.Kind == KindAccess {
		var err error
		if a.Duration, err = approvedDuration(*a, e, set); err != nil {
			return arg, err
		}
	}
	if a.Kind != KindCommand {
		arg.GrantSecs = new(a.Duration.Seconds())
	}
	return arg, nil
}

// approvedDuration is the grant duration of an approved access request under its terms and the org limits.
func approvedDuration(a Approval, e evaluator, set Settings) (time.Duration, error) {
	t, _ := e.terms(a)
	return grantDuration(a.Duration, t, set.GrantMaxTTL, set.GrantDefaultTTL, false)
}

// announce tells the outcome of a decision: NOTIFY for a command, grants and
// mail for an access request; a plan needs neither (step match reads it).
func (s *Service) announce(ctx context.Context, st *dbq.Queries, tx pgx.Tx, e evaluator, a, out Approval, ts []target, approve bool, comment string) error {
	switch a.Kind {
	case KindPlan:
		return nil
	case KindCommand:
		if out.InstanceID == nil {
			return nil
		}
		return st.NotifyApprovalDecided(ctx, out.InstanceID.String()+":"+out.ID.String())
	}
	if approve {
		if err := grant(ctx, st, tx, out, ts, a.Duration, out.DecidedBy); err != nil {
			return err
		}
	}
	requester, ok := e.members[a.RequesterID]
	if !ok { // disabled or expired meanwhile
		return nil
	}
	return s.mail(ctx, tx, []member{requester}, "access_decision", map[string]string{
		"url": s.RequestURL(out.ID), "resource": e.resourceText(a), "status": out.Status, "comment": comment})
}

// decide runs the guarded update; with no row it tells an expired request from a decided one.
func decide(ctx context.Context, st *dbq.Queries, arg dbq.DecideApprovalParams) (Approval, error) {
	row, err := st.DecideApproval(ctx, arg)
	if errors.Is(err, pgx.ErrNoRows) {
		state, serr := st.GetApprovalState(ctx, dbq.GetApprovalStateParams{ID: arg.ID, OrgID: arg.OrgID})
		switch {
		case errors.Is(serr, pgx.ErrNoRows):
			return Approval{}, errNotFound
		case serr != nil:
			return Approval{}, serr
		case state.Status == StatusExpired || (state.Status == StatusPending && state.Overdue):
			return Approval{}, errExpired
		}
		return Approval{}, errNotPending
	}
	if err != nil {
		return Approval{}, err
	}
	return toApproval(row)
}
