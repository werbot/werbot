package access

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// Refusals of the module services.
var (
	errApprovalNotFound = fmt.Errorf("approval not found: %w", apperr.ErrNotFound)
	errPolicyNotFound   = fmt.Errorf("approval policy not found: %w", apperr.ErrNotFound)
	errRuleNotManual    = fmt.Errorf("approval rules apply only to manual policies: %w", apperr.ErrInvalidArgument)
	errGrantUntil       = fmt.Errorf("grant until has passed: %w", sdk.ErrNotEligible)
	errGrantUndecided   = fmt.Errorf("grant until needs a vote that decides the request: %w", apperr.ErrInvalidArgument)
)

// sourceName is the form of where a vote or an added approver came from.
var sourceName = regexp.MustCompile(`^[a-z]{1,16}$`)

// sdkErrs are the core refusals a module tells apart, by their sdk error.
var sdkErrs = []struct{ core, sdk error }{
	{errCannotDecide, sdk.ErrNotEligible},
	{errChatDisabled, sdk.ErrNotEligible},
	{errAlreadyVoted, sdk.ErrNotEligible},
	{orgstate.ErrSuspended, sdk.ErrNotEligible},
	{orgstate.ErrBlocked, sdk.ErrNotEligible},
	{orgstate.ErrPendingDeletion, sdk.ErrNotEligible},
	{orgstate.ErrPurging, sdk.ErrNotEligible},
	{errNotPending, sdk.ErrNotPending},
	{errExpired, sdk.ErrNotPending},
	{apperr.ErrNotFound, sdk.ErrNotFound},
	{apperr.ErrInvalidArgument, sdk.ErrInvalidArgument},
}

// sdkErr wraps err in the sdk error of its class, keeping the core text;
// other errors pass as they are.
func sdkErr(err error) error {
	for _, e := range sdkErrs {
		if errors.Is(err, e.core) {
			return fmt.Errorf("%w: %w", e.sdk, err)
		}
	}
	return err
}

// Approvals returns the approval services of s for modules.
func (s *Service) Approvals() sdk.Approvals { return sdkApprovals{s: s} }

// sdkApprovals is Service as sdk.Approvals.
type sdkApprovals struct {
	sdk.Implemented
	s *Service
}

var _ sdk.Approvals = sdkApprovals{}

// Decide votes as actorUserID, an enabled member who may vote on the
// approval, in the approval's organization.
func (x sdkApprovals) Decide(ctx context.Context, approvalID, actorUserID uuid.UUID, decision, comment, via string) error {
	if via == sdk.ViaUI || via == sdk.ViaOnCall {
		return sdkErr(invalid("via %q is reserved", via))
	}
	in, err := x.s.voteOf(decision, comment, via)
	if err != nil {
		return sdkErr(err)
	}
	a, err := x.Get(ctx, approvalID)
	if err != nil {
		return err
	}
	set, err := x.s.settings.AccessSettings(ctx, a.OrgID)
	if err != nil {
		return err
	}
	return sdkErr(x.s.tx(ctx, a.OrgID, actorUserID, func(st *dbq.Queries, tx pgx.Tx) error {
		_, err := x.s.voteOn(ctx, st, tx, a.OrgID, actorUserID, approvalID, in, set)
		return err
	}))
}

// voteOn is vote on approval id of orgID, which exists: a user who does
// not see it may not vote on it.
func (s *Service) voteOn(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID, user, id uuid.UUID, in voteInput, set Settings) (Approval, error) {
	out, err := s.vote(ctx, st, tx, orgID, user, id, in, set)
	if errors.Is(err, errNotFound) {
		return Approval{}, errCannotDecide
	}
	return out, err
}

// AddVote votes v as the system in tx, on an approval of the organization
// of tx, after limiting its grant to v.GrantUntil, which only a deciding
// vote may carry; a refusal changes nothing. It uses no connection but
// tx's while the plan of the organization is cached, as it is in a hook, in a
// handler and in a job of an organization. Elsewhere, as in a periodic job,
// ask Host.Grant for the organization before tx opens.
func (x sdkApprovals) AddVote(ctx context.Context, tx pgx.Tx, approvalID uuid.UUID, v sdk.Vote) error {
	in, err := x.s.voteOf(v.Decision, v.Comment, v.Via)
	if err != nil {
		return sdkErr(err)
	}
	in.Auto = true
	org, err := txOrg(ctx, newStore(tx), approvalID)
	if err != nil {
		return sdkErr(err)
	}
	set, err := grantSettings(ctx, newStore(tx), org)
	if err != nil {
		return err
	}
	return sdkErr(pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { //nolint:forbidigo // savepoint on the caller's tx, not a pool
		return x.s.autoVote(ctx, sp, org, approvalID, v, in, set)
	}))
}

// autoVote limits the grant of approval id to v.GrantUntil and casts in as
// v.UserID in tx; a GrantUntil on a vote that leaves it pending is refused.
func (s *Service) autoVote(ctx context.Context, tx pgx.Tx, org, id uuid.UUID, v sdk.Vote, in voteInput, set Settings) error {
	st := newStore(tx)
	if in.Approve && !v.GrantUntil.IsZero() {
		n, err := st.SetApprovalDuration(ctx, dbq.SetApprovalDurationParams{Until: v.GrantUntil, ID: id, OrgID: org})
		if err != nil || n == 0 {
			return cmp.Or(err, errGrantUntil)
		}
	}
	out, err := s.voteOn(ctx, st, tx, org, v.UserID, id, in, set)
	if err == nil && !v.GrantUntil.IsZero() && out.Status == StatusPending {
		return errGrantUndecided
	}
	return err
}

// grantSettings are the grant limits of orgID, read with st: the settings
// source would take a second connection while the caller's tx holds one.
func grantSettings(ctx context.Context, st *dbq.Queries, orgID uuid.UUID) (Settings, error) {
	r, err := st.GrantSettings(ctx, orgID)
	return Settings{GrantDefaultTTL: time.Duration(r.GrantDefaultTtlSecs) * time.Second,
		GrantMaxTTL: time.Duration(r.GrantMaxTtlSecs) * time.Second}, err
}

// Get returns approval id of the caller's organization (callerOrg) with its
// title, URL, policy, the end of its live grants, its risk and, while a
// policy context provider is active, its facts.
func (x sdkApprovals) Get(ctx context.Context, approvalID uuid.UUID) (sdk.Approval, error) {
	org, user, err := callerOrg(ctx)
	if err != nil {
		return sdk.Approval{}, err
	}
	facts := len(x.s.activeContexts(ctx, org)) > 0
	var out sdk.Approval
	err = dbx.InOrg(ctx, x.s.pool, org, user, func(tx pgx.Tx) error {
		row, err := newStore(tx).GetApprovalAnyOrg(ctx, approvalID)
		if err == nil && row.Approval.OrgID != org {
			err = pgx.ErrNoRows
		}
		if err != nil {
			return err
		}
		if out, err = x.s.sdkOf(row); err != nil || !facts {
			return err
		}
		return storedFacts(ctx, tx, row.Approval, &out)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sdk.Approval{}, sdkErr(errApprovalNotFound)
	}
	return out, err
}

// callerOrg is the organization and user of a module call that takes no tx
// and no organization: the principal's, else the organization of ctx (a
// job's org_id or Host.WithOrg) without a user; none is dbx.ErrNoOrg.
func callerOrg(ctx context.Context) (org, user uuid.UUID, err error) {
	if p, ok := principal.From(ctx); ok {
		return p.OrgID, p.UserID, nil
	}
	if org, ok := tenancy.OrgFrom(ctx); ok {
		return org, uuid.Nil, nil
	}
	return uuid.Nil, uuid.Nil, dbx.ErrNoOrg
}

// AddApprovers adds the enabled members among userIDs, but the requester,
// to the current step of a pending approval of the organization of tx, and
// mails and audits those it added.
func (x sdkApprovals) AddApprovers(ctx context.Context, tx pgx.Tx, approvalID uuid.UUID, userIDs []uuid.UUID, source string) error {
	if !sourceName.MatchString(source) {
		return sdkErr(invalid("source must match %s", sourceName))
	}
	return sdkErr(x.s.addApprovers(ctx, tx, approvalID, userIDs, source))
}

func (s *Service) addApprovers(ctx context.Context, tx pgx.Tx, id uuid.UUID, users []uuid.UUID, source string) error {
	st := newStore(tx)
	org, err := txOrg(ctx, st, id)
	if err != nil {
		return err
	}
	row, err := st.LockApproval(ctx, dbq.LockApprovalParams{ID: id, OrgID: org})
	if err != nil {
		return err
	}
	if err := pendingError(row); err != nil {
		return err
	}
	added, err := st.InsertApprovers(ctx, dbq.InsertApproversParams{Source: source, UserIds: users, ID: id, OrgID: org})
	if err != nil || len(added) == 0 {
		return err
	}
	if err := auditAs(ctx, tx, org, "system", nil, "access.request.approvers_add", "approval", id,
		map[string]any{"user_ids": added, "source": source}); err != nil {
		return err
	}
	a, e, err := s.load(ctx, st, org, row.Approval)
	if err != nil {
		return err
	}
	return s.mailRequest(ctx, tx, e, a, e.membersWhere(func(m member) bool { return slices.Contains(added, m.UserID) }))
}

// ResolveSubjects returns the enabled members of orgID that subj names,
// ascending; anyone else is skipped.
func (sdkApprovals) ResolveSubjects(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, subj sdk.Subjects) ([]uuid.UUID, error) {
	return newStore(tx).ResolveSubjects(ctx, dbq.ResolveSubjectsParams{OrgID: orgID, UserIds: subj.Users, TeamIds: subj.Teams})
}

// SetPolicyRule sets the rule of policy policyID of orgID; "" removes it.
// The update runs in a savepoint, so a refusal leaves tx usable.
func (sdkApprovals) SetPolicyRule(ctx context.Context, tx pgx.Tx, orgID, policyID uuid.UUID, rule string) error {
	if rule != "" && !sdk.ValidRuleName(rule) {
		return sdkErr(invalid("invalid approval rule name %q", rule))
	}
	var n int64
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) (err error) { //nolint:forbidigo // savepoint on the caller's tx, not a pool
		n, err = newStore(sp).SetPolicyRule(ctx, dbq.SetPolicyRuleParams{Rule: rule, ID: policyID, OrgID: orgID})
		return err
	})
	if refusal, ok := policyRefusals[pgConstraint(err)]; ok {
		return sdkErr(refusal)
	}
	switch {
	case pgConstraint(err) == "approval_policy_rule_check":
		err = invalid("invalid approval rule name %q", rule)
	case err == nil && n == 0:
		err = errPolicyNotFound
	}
	return sdkErr(err)
}

// voteOf is a module's vote: decision approve or deny, via a source name
// but ui, and a comment as the UI takes it; a via that is a channel kind
// makes it a chat vote.
func (s *Service) voteOf(decision, comment, via string) (voteInput, error) {
	if decision != sdk.VoteApprove && decision != sdk.VoteDeny {
		return voteInput{}, invalid("decision must be %q or %q", sdk.VoteApprove, sdk.VoteDeny)
	}
	if !sourceName.MatchString(via) || via == sdk.ViaUI {
		return voteInput{}, invalid("via must match %s and not be %q", sourceName, sdk.ViaUI)
	}
	comment, err := text("comment", comment)
	return voteInput{Approve: decision == sdk.VoteApprove, Comment: comment, Via: via, Chat: s.reg.channels[via]}, err
}

// txOrg is the organization of approval id when it is the organization of
// the transaction of st.
func txOrg(ctx context.Context, st *dbq.Queries, id uuid.UUID) (uuid.UUID, error) {
	org, err := st.ApprovalOrg(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, errApprovalNotFound
	}
	return org, err
}
