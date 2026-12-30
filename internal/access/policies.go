package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Refusals of policy writes.
var (
	// errRuleManaged refuses a rule the API was asked to set: modules set rules.
	errRuleManaged        = fmt.Errorf("approval rule is managed by its module: %w", apperr.ErrInvalidArgument)
	errConditionNotManual = fmt.Errorf("auto condition applies only to manual policies: %w", apperr.ErrInvalidArgument)
	errRuleAndCondition   = fmt.Errorf("approval rule and auto condition cannot be combined: %w", apperr.ErrInvalidArgument)
)

// policyRefusals are the refusals of the approval_policy constraints that
// tie a module rule and an auto condition to manual policies.
var policyRefusals = map[string]error{
	"approval_policy_rule_manual":           errRuleNotManual,
	"approval_policy_auto_condition_manual": errConditionNotManual,
	"approval_policy_auto_condition_rule":   errRuleAndCondition,
}

const (
	defaultPolicyDuration = 8 * time.Hour
	minPolicyDuration     = time.Minute
	maxPolicyDuration     = 14 * 24 * time.Hour
	maxSelectorResources  = 100
)

// distinct counts the different ids.
func distinct(ids []uuid.UUID) int {
	set := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return len(set)
}

func (s Selector) validate() error {
	if (len(s.ResourceIDs) > 0) == (len(s.Labels) > 0) {
		return invalid("set exactly one of resources and labels in the selector")
	}
	if len(s.ResourceIDs) > maxSelectorResources {
		return invalid("at most %d selector resources", maxSelectorResources)
	}
	if len(s.Labels) > maxSelectorLabels {
		return invalid("at most %d selector labels", maxSelectorLabels)
	}
	for k, v := range s.Labels {
		if !labelKeyRe.MatchString(k) {
			return invalid("label key %q must match %s", k, labelKeyRe)
		}
		if !labelValueRe.MatchString(v) {
			return invalid("label value of %q must match %s", k, labelValueRe)
		}
	}
	return nil
}

// validate checks the policy and fills the default duration; it does not look at the database.
func (p *ApprovalPolicy) validate() error {
	if n := len(p.Name); n < 1 || n > 63 {
		return invalid("name must have 1 to 63 bytes")
	}
	if p.Mode != ModeManual && p.Mode != ModeAuto {
		return invalid("mode must be %s or %s", ModeManual, ModeAuto)
	}
	if p.MaxDuration == 0 {
		p.MaxDuration = defaultPolicyDuration
	}
	if p.MaxDuration < minPolicyDuration || p.MaxDuration > maxPolicyDuration {
		return invalid("max duration must be between %s and %s", minPolicyDuration, maxPolicyDuration)
	}
	if err := p.Selector.validate(); err != nil {
		return err
	}
	r := p.Requesters
	if len(r.Users) == 0 && len(r.Teams) == 0 && !r.AllUsers && !r.AllAgents {
		return invalid("requesters must not be empty")
	}
	if p.Approvers.AllUsers || p.Approvers.AllAgents {
		return invalid("approvers are users and teams only")
	}
	return nil
}

// checkRefs refuses users, teams and resources of another organization.
func (p ApprovalPolicy) checkRefs(ctx context.Context, st *dbq.Queries, orgID uuid.UUID) error {
	users := append(append([]uuid.UUID(nil), p.Requesters.Users...), p.Approvers.Users...)
	teams := append(append([]uuid.UUID(nil), p.Requesters.Teams...), p.Approvers.Teams...)
	n, err := st.CountPolicyRefs(ctx, dbq.CountPolicyRefsParams{OrgID: orgID, ResourceIds: p.Selector.ResourceIDs, UserIds: users, TeamIds: teams})
	if err != nil {
		return err
	}
	if int(n.Users) != distinct(users) || int(n.Teams) != distinct(teams) {
		return invalid("subject is not in organization")
	}
	if int(n.Resources) != distinct(p.Selector.ResourceIDs) {
		return invalid("resource is not in organization")
	}
	return nil
}

func toPolicy(r dbq.ListApprovalPoliciesRow) (ApprovalPolicy, error) {
	p := ApprovalPolicy{ID: r.ID, OrgID: r.OrgID, Name: r.Name, Mode: r.Mode, MaxDuration: time.Duration(r.MaxDurationSecs) * time.Second,
		RequireReason: r.RequireReason, FourEyes: r.FourEyes, BreakGlass: r.BreakGlass, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt,
		ChatApprove: r.ChatApprove}
	if r.Rule != nil {
		p.Rule = *r.Rule
	}
	if r.AutoCondition != nil {
		p.AutoCondition = *r.AutoCondition
	}
	for _, f := range []struct {
		raw []byte
		to  any
	}{{r.ResourceSelector, &p.Selector}, {r.Requesters, &p.Requesters}, {r.Approvers, &p.Approvers}} {
		if err := json.Unmarshal(f.raw, f.to); err != nil {
			return ApprovalPolicy{}, fmt.Errorf("access: decode policy %s: %w", r.ID, err)
		}
	}
	return p, nil
}

// ListApprovalPolicies returns the policies of the organization by name.
func (s *Service) ListApprovalPolicies(ctx context.Context, orgID uuid.UUID) ([]ApprovalPolicy, error) {
	p, _ := principal.From(ctx)
	var out []ApprovalPolicy
	err := s.tx(ctx, orgID, p.UserID, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.ListApprovalPolicies(ctx, orgID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			pol, err := toPolicy(r)
			if err != nil {
				return err
			}
			out = append(out, pol)
		}
		return nil
	})
	return out, err
}

// CreateApprovalPolicy adds a policy to the organization of p.
func (s *Service) CreateApprovalPolicy(ctx context.Context, p principal.Principal, in ApprovalPolicy) (ApprovalPolicy, error) {
	return s.writePolicy(ctx, p, in, &in.AutoCondition, "approval_policy.create", func(st *dbq.Queries, arg dbq.UpdateApprovalPolicyParams, _ map[string]any) (dbq.ListApprovalPoliciesRow, error) {
		row, err := st.CreateApprovalPolicy(ctx, dbq.CreateApprovalPolicyParams{OrgID: p.OrgID, Name: arg.Name, ResourceSelector: arg.ResourceSelector,
			Requesters: arg.Requesters, Approvers: arg.Approvers, Mode: arg.Mode, MaxDurationSecs: arg.MaxDurationSecs,
			RequireReason: arg.RequireReason, FourEyes: arg.FourEyes, BreakGlass: arg.BreakGlass, CreatedBy: &p.UserID,
			ChatApprove: arg.ChatApprove, AutoCondition: arg.AutoCondition})
		return dbq.ListApprovalPoliciesRow(row), err
	})
}

// UpdateApprovalPolicy replaces the policy in.ID as a whole; in.SetRule ""
// removes its module rule first, so the same update may make it auto.
func (s *Service) UpdateApprovalPolicy(ctx context.Context, p principal.Principal, in ApprovalPolicy) (ApprovalPolicy, error) {
	return s.writePolicy(ctx, p, in, in.SetAutoCondition, "approval_policy.update", func(st *dbq.Queries, arg dbq.UpdateApprovalPolicyParams, data map[string]any) (dbq.ListApprovalPoliciesRow, error) {
		removed, err := removeRule(ctx, st, p.OrgID, in)
		if err != nil {
			return dbq.ListApprovalPoliciesRow{}, err
		}
		if removed {
			data["rule"] = ""
		}
		arg.ID = in.ID
		row, err := st.UpdateApprovalPolicy(ctx, arg)
		return dbq.ListApprovalPoliciesRow(row), err
	})
}

// removeRule applies in.SetRule to the policy in.ID of orgID and reports
// whether it removed a module rule: nil and the current rule keep it, ""
// removes it, any other value is errRuleManaged.
func removeRule(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, in ApprovalPolicy) (bool, error) {
	if in.SetRule == nil {
		return false, nil
	}
	rows, err := st.ListApprovalPolicies(ctx, orgID)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(rows, func(r dbq.ListApprovalPoliciesRow) bool { return r.ID == in.ID })
	if i < 0 {
		return false, pgx.ErrNoRows
	}
	current := ""
	if rows[i].Rule != nil {
		current = *rows[i].Rule
	}
	switch {
	case *in.SetRule == current:
		return false, nil
	case *in.SetRule != "":
		return false, errRuleManaged
	}
	_, err = st.SetPolicyRule(ctx, dbq.SetPolicyRuleParams{Rule: "", ID: in.ID, OrgID: orgID})
	return err == nil, err
}

// writePolicy validates in and the auto condition cond (nil keeps it, ""
// removes it), runs write and audits it in one transaction; write may add to
// the audit data.
func (s *Service) writePolicy(ctx context.Context, p principal.Principal, in ApprovalPolicy, cond *string, action string,
	write func(*dbq.Queries, dbq.UpdateApprovalPolicyParams, map[string]any) (dbq.ListApprovalPoliciesRow, error)) (ApprovalPolicy, error) {
	if err := s.checkPolicy(&in, cond); err != nil {
		return ApprovalPolicy{}, err
	}
	arg := dbq.UpdateApprovalPolicyParams{OrgID: p.OrgID, Name: in.Name, Mode: in.Mode, MaxDurationSecs: in.MaxDuration.Seconds(),
		RequireReason: in.RequireReason, FourEyes: in.FourEyes, BreakGlass: in.BreakGlass, ChatApprove: in.ChatApprove, AutoCondition: cond}
	var err error
	for _, f := range []struct {
		from any
		to   *[]byte
	}{{in.Selector, &arg.ResourceSelector}, {in.Requesters, &arg.Requesters}, {in.Approvers, &arg.Approvers}} {
		if *f.to, err = json.Marshal(f.from); err != nil {
			return ApprovalPolicy{}, err
		}
	}
	var out ApprovalPolicy
	err = s.tx(ctx, p.OrgID, p.UserID, func(st *dbq.Queries, tx pgx.Tx) error {
		if err := in.checkRefs(ctx, st, p.OrgID); err != nil {
			return err
		}
		data := map[string]any{}
		row, err := write(st, arg, data)
		if err != nil {
			return err
		}
		if out, err = toPolicy(row); err != nil {
			return err
		}
		data["name"], data["mode"], data["break_glass"], data["chat_approve"] = out.Name, out.Mode, out.BreakGlass, out.ChatApprove
		data["auto_condition"] = out.AutoCondition
		return audit(ctx, tx, p.OrgID, p.UserID, action, "approval_policy", out.ID, data)
	})
	if refusal, ok := policyRefusals[pgConstraint(err)]; ok {
		return ApprovalPolicy{}, refusal
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ApprovalPolicy{}, fmt.Errorf("approval policy not found: %w", apperr.ErrNotFound)
	case isUniqueViolation(err):
		return ApprovalPolicy{}, fmt.Errorf("approval policy name is taken: %w", apperr.ErrAlreadyExists)
	}
	return out, err
}

// checkPolicy validates in (filling its default duration), then refuses a new
// auto condition cond on an auto policy and one ValidateCondition refuses;
// nil and "" (keep, remove) pass. The rule of the policy is checked by the
// approval_policy_auto_condition_rule constraint.
func (s *Service) checkPolicy(in *ApprovalPolicy, cond *string) error {
	if err := in.validate(); err != nil {
		return err
	}
	switch {
	case cond == nil || *cond == "":
		return nil
	case in.Mode == ModeAuto:
		return errConditionNotManual
	case s.cfg.ValidateCondition == nil:
		return invalid("auto conditions are not available")
	}
	if err := s.cfg.ValidateCondition(*cond); err != nil {
		return fmt.Errorf("%w: %w", apperr.ErrInvalidArgument, err)
	}
	return nil
}

// DeleteApprovalPolicy removes a policy; approvals made under it keep their history.
func (s *Service) DeleteApprovalPolicy(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	return s.tx(ctx, p.OrgID, p.UserID, func(st *dbq.Queries, tx pgx.Tx) error {
		row, err := st.DeleteApprovalPolicy(ctx, dbq.DeleteApprovalPolicyParams{ID: id, OrgID: p.OrgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("approval policy not found: %w", apperr.ErrNotFound)
		}
		if err != nil {
			return err
		}
		return audit(ctx, tx, p.OrgID, p.UserID, "approval_policy.delete", "approval_policy", id,
			map[string]any{"name": row.Name, "mode": row.Mode, "break_glass": row.BreakGlass})
	})
}
