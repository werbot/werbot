package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const maxReason = 1024

func denied(msg string) error { return fmt.Errorf("%s: %w", msg, apperr.ErrPermissionDenied) }
func failed(msg string) error { return fmt.Errorf("%s: %w", msg, apperr.ErrFailedPrecondition) }

// errRequesterGone refuses a request of somebody who is no member any more.
var errRequesterGone = denied("requester is no longer a member of the organization")

// text trims s and refuses more than maxReason characters.
func text(name, s string) (string, error) {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxReason {
		return "", invalid("%s must have at most %d characters", name, maxReason)
	}
	return s, nil
}

func (in CreateRequestInput) validate() error {
	if (in.ResourceID != nil) == (len(in.Selector) > 0) {
		return invalid("set exactly one of resource and label selector")
	}
	if in.ResourceID == nil {
		return Selector{Labels: in.Selector}.validate()
	}
	return nil
}

func toApproval(r dbq.Approval) (Approval, error) {
	a := Approval{ID: r.ID, OrgID: r.OrgID, RequesterID: r.RequesterUserID, Kind: ApprovalKind(r.Kind), AgentRunID: r.AgentRunID,
		ResourceID: r.ResourceID, PolicyID: r.PolicyID, DecidedBy: r.DecidedBy, InstanceID: r.GatewayInstanceID,
		Duration:      time.Duration(r.Duration.Microseconds)*time.Microsecond + time.Duration(r.Duration.Days)*24*time.Hour,
		CommandSHA256: r.CommandSha256, Classes: r.Classes, Reason: r.Reason, Status: r.Status, Comment: r.Comment,
		BreakGlass: r.BreakGlass, ExpiresAt: r.ExpiresAt, CreatedAt: r.CreatedAt, DecidedAt: r.DecidedAt,
		Step: int(r.Step), StepDeadline: r.StepDeadline, RuleSnapshot: r.RuleSnapshot}
	if r.Rule != nil {
		a.Rule = *r.Rule
	}
	if r.Command != nil {
		a.Command = *r.Command
	}
	if r.Explanation != nil {
		a.Explanation = *r.Explanation
	}
	if r.Ticket != nil {
		a.Ticket = *r.Ticket
	}
	if r.Risk != nil {
		a.Risk = new(int(*r.Risk))
	}
	if r.LabelSelector != nil {
		if err := json.Unmarshal(r.LabelSelector, &a.Selector); err != nil {
			return Approval{}, fmt.Errorf("access: selector of approval %s: %w", r.ID, err)
		}
	}
	return a, nil
}

// insert stores a (stamped) with status, expiring ttl after its creation,
// and returns the stored row.
func insert(ctx context.Context, st *dbq.Queries, a Approval, status string, ttl time.Duration) (Approval, error) {
	arg := dbq.CreateApprovalParams{ID: a.ID, OrgID: a.OrgID, Kind: string(a.Kind), RequesterUserID: a.RequesterID, AgentRunID: a.AgentRunID,
		ResourceID: a.ResourceID, CommandSha256: a.CommandSHA256, Classes: a.Classes, Reason: a.Reason, PolicyID: a.PolicyID,
		BreakGlass: a.BreakGlass, Status: status, ExpiresSecs: ttl.Seconds(), GatewayInstanceID: a.InstanceID, CreatedAt: a.CreatedAt}
	if a.Risk != nil {
		arg.Risk = new(int32(*a.Risk)) //nolint:gosec // a risk is 0–100
	}
	if a.Kind == KindCommand {
		arg.Command = &a.Command
	} else {
		arg.DurationSecs = new(a.Duration.Seconds())
	}
	if a.Ticket != "" {
		arg.Ticket = &a.Ticket
	}
	if len(a.Selector) > 0 {
		var err error
		if arg.LabelSelector, err = json.Marshal(a.Selector); err != nil {
			return Approval{}, err
		}
	}
	row, err := st.CreateApproval(ctx, arg)
	if pgConstraint(err) == "approval_org_id_requester_user_id_fkey" { // a support access that ended while the call waited
		return Approval{}, errRequesterGone
	}
	if err != nil {
		return Approval{}, err
	}
	return toApproval(row)
}

// targetIDs returns the resource ids of ts.
func targetIDs(ts []target) []uuid.UUID {
	ids := make([]uuid.UUID, len(ts))
	for i, t := range ts {
		ids[i] = t.ID
	}
	return ids
}

// grant gives the requester of a every resource of ts for d and audits each grant.
func grant(ctx context.Context, st *dbq.Queries, tx pgx.Tx, a Approval, ts []target, d time.Duration, actor *uuid.UUID) error {
	var createdBy *uuid.UUID
	if a.BreakGlass {
		createdBy = &a.RequesterID
	}
	rows, err := st.CreateGrants(ctx, dbq.CreateGrantsParams{OrgID: a.OrgID, ApprovalID: a.ID, UserID: a.RequesterID,
		DurationSecs: d.Seconds(), BreakGlass: a.BreakGlass, CreatedBy: createdBy, ResourceIds: targetIDs(ts)})
	if err != nil {
		return err
	}
	kind := "user"
	if actor == nil {
		kind = "system"
	}
	for _, g := range rows {
		if err := auditAs(ctx, tx, a.OrgID, kind, actor, "access.grant.create", "access_grant", g.ID, map[string]any{
			"approval_id": a.ID, "user_id": a.RequesterID, "resource_id": g.ResourceID, "expires_at": g.ExpiresAt, "break_glass": a.BreakGlass,
		}); err != nil {
			return err
		}
	}
	return nil
}

// CreateRequest asks for access for p: auto and break-glass requests are approved at once, others wait for an approver.
// A run token (p.RunID set) asks for its sponsor through policies of all agents only; the request keeps the run.
func (s *Service) CreateRequest(ctx context.Context, p principal.Principal, in CreateRequestInput) (Approval, error) {
	if err := in.validate(); err != nil {
		return Approval{}, err
	}
	reason, err := text("reason", in.Reason)
	if err != nil {
		return Approval{}, err
	}
	ticket, err := normalizeTicket(in.Ticket)
	if err != nil {
		return Approval{}, err
	}
	done, err := s.supportPlace(ctx, p)
	if err != nil {
		return Approval{}, err
	}
	defer done()
	if err := s.limitSupport(ctx, p); err != nil {
		return Approval{}, err
	}
	set, err := s.settings.AccessSettings(ctx, p.OrgID)
	if err != nil {
		return Approval{}, err
	}
	a := Approval{OrgID: p.OrgID, RequesterID: p.UserID, AgentRunID: p.RunID, Kind: KindAccess, ResourceID: in.ResourceID,
		Selector: in.Selector, Reason: reason, BreakGlass: in.BreakGlass, Ticket: ticket}
	stamp(&a)
	attrs, err := s.contextFor(ctx, &a)
	if err != nil {
		return Approval{}, err
	}
	err = s.tx(ctx, p.OrgID, p.UserID, func(st *dbq.Queries, tx pgx.Tx) error {
		return s.createTx(ctx, st, tx, &a, in, set, attrs)
	})
	if err != nil {
		return Approval{}, err
	}
	return a, nil
}

// createApproved stores an auto or break-glass request as approved, grants
// it and then runs the hooks; byCondition are the policies whose auto
// condition approved it.
func (s *Service) createApproved(ctx context.Context, st *dbq.Queries, tx pgx.Tx, e evaluator, a *Approval, ts []target, byCondition []uuid.UUID) error {
	if a.BreakGlass {
		if err := st.LockRequester(ctx, a.RequesterID); err != nil {
			return err
		}
	}
	stored, err := insert(ctx, st, *a, StatusApproved, a.Duration)
	if err != nil {
		return err
	}
	*a = stored
	s.setView(e, a)
	if err := audit(ctx, tx, a.OrgID, a.RequesterID, "access.request.create", "approval", a.ID, createData(*a, byCondition)); err != nil {
		return err
	}
	if err := s.grantApproved(ctx, st, tx, e, *a, ts); err != nil {
		return err
	}
	return runHooks(ctx, tx, s.ActiveHooks(ctx, a.OrgID), *a)
}

// grantApproved grants a new auto or break-glass request a; break-glass
// mails the owners and admins and tells the channels.
func (s *Service) grantApproved(ctx context.Context, st *dbq.Queries, tx pgx.Tx, e evaluator, a Approval, ts []target) error {
	if !a.BreakGlass {
		if err := auditAs(ctx, tx, a.OrgID, "system", nil, "access.request.approve", "approval", a.ID, map[string]any{"auto": true}); err != nil {
			return err
		}
		return grant(ctx, st, tx, a, ts, a.Duration, nil)
	}
	if err := audit(ctx, tx, a.OrgID, a.RequesterID, "access.break_glass", "approval", a.ID, map[string]any{
		"approval_id": a.ID, "resource_ids": targetIDs(ts), "duration": formatDuration(a.Duration), "reason": a.Reason,
	}); err != nil {
		return err
	}
	if err := grant(ctx, st, tx, a, ts, a.Duration, &a.RequesterID); err != nil {
		return err
	}
	managers := e.membersWhere(func(m member) bool { return isManager(m.Role) })
	if err := s.mail(ctx, tx, managers, "break_glass", map[string]string{
		"url": s.RequestURL(a.ID), "requester": e.members[a.RequesterID].Login, "resource": e.resourceText(a), "reason": a.Reason}); err != nil {
		return err
	}
	return s.channelEvent(ctx, tx, sdk.NotifyBreakGlass, a, memberIDs(managers))
}

// createData is the audit data of a new access request; byCondition are
// the policies whose auto condition approved it.
func createData(a Approval, byCondition []uuid.UUID) map[string]any {
	d := withRisk(map[string]any{"kind": a.Kind, "duration": formatDuration(a.Duration), "break_glass": a.BreakGlass}, a)
	if len(byCondition) > 0 {
		d["auto_condition_policy_ids"] = byCondition
	}
	if a.ResourceID != nil {
		d["resource_id"] = a.ResourceID
	} else {
		d["label_selector"] = a.Selector
	}
	if a.Ticket != "" {
		d["ticket"] = a.Ticket
	}
	return d
}

// Cancel withdraws a pending access request of p and tells the channels; a
// request of someone else (for a run token: of anything but its run) is not
// found.
func (s *Service) Cancel(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	return s.tx(ctx, p.OrgID, p.UserID, func(st *dbq.Queries, tx pgx.Tx) error {
		_, err := st.CancelApproval(ctx, dbq.CancelApprovalParams{ID: id, OrgID: p.OrgID, RequesterUserID: p.UserID, AgentRunID: p.RunID})
		if errors.Is(err, pgx.ErrNoRows) {
			row, gerr := st.GetApproval(ctx, dbq.GetApprovalParams{ID: id, OrgID: p.OrgID})
			switch {
			case errors.Is(gerr, pgx.ErrNoRows) || (gerr == nil && !ownAccessRequest(row, p)):
				return fmt.Errorf("request not found: %w", apperr.ErrNotFound)
			case gerr != nil:
				return gerr
			}
			return failed("request is not pending")
		}
		if err != nil {
			return err
		}
		if err := audit(ctx, tx, p.OrgID, p.UserID, "access.request.cancel", "approval", id, nil); err != nil {
			return err
		}
		return s.channelEvent(ctx, tx, sdk.NotifyApproval, Approval{ID: id, OrgID: p.OrgID}, nil)
	})
}

// ownAccessRequest reports whether row is an access request of p; a run
// token owns only the requests of its run.
func ownAccessRequest(row dbq.Approval, p principal.Principal) bool {
	ownRun := p.RunID == nil || (row.AgentRunID != nil && *row.AgentRunID == *p.RunID)
	return row.RequesterUserID == p.UserID && row.Kind == string(KindAccess) && ownRun
}
