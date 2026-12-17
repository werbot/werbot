package access

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// planMailMax caps the steps listed in the access_request email of a plan.
const planMailMax = 4 << 10

// createPlan stores a as a pending plan with its steps, waiting at most
// pendingTTL, audits it, runs the hooks, tells the channels and mails those
// who may approve every step.
func (s *Service) createPlan(ctx context.Context, st *dbq.Queries, tx pgx.Tx, a *Approval, pendingTTL time.Duration) error {
	e, err := loadEvaluator(ctx, st, a.OrgID)
	if err != nil {
		return err
	}
	a.PolicyID = e.planPolicy(*a)
	steps := a.Steps
	to, err := s.storePending(ctx, st, tx, e, a, e.membersWhere(func(m member) bool { return e.canDecide(*a, m.UserID) }), pendingTTL)
	if err != nil {
		return err
	}
	a.Steps = steps
	// ponytail: one INSERT per step (at most PlanMaxSteps); a batch if plans grow
	for _, p := range a.Steps {
		if err := st.CreatePlanStep(ctx, dbq.CreatePlanStepParams{ApprovalID: a.ID, Idx: int32(p.Idx), OrgID: a.OrgID, //nolint:gosec // idx < PlanMaxSteps
			ResourceID: p.ResourceID, Text: p.Text, StepSha: p.SHA256, Classes: p.Classes, Decision: p.Decision}); err != nil {
			return err
		}
	}
	if err := audit(ctx, tx, a.OrgID, a.RequesterID, "access.request.create", "approval", a.ID,
		withRisk(map[string]any{"kind": KindPlan, "steps": len(a.Steps)}, *a)); err != nil {
		return err
	}
	if to, err = s.started(ctx, st, tx, a, to); err != nil {
		return err
	}
	if err := s.pendingEvent(ctx, tx, *a, to); err != nil {
		return err
	}
	return s.mail(ctx, tx, to, "access_request", s.planMail(e, *a))
}

// stepApproval is the command approval a step of plan a stands for.
func stepApproval(a Approval, p PlanStep) Approval {
	return Approval{OrgID: a.OrgID, RequesterID: a.RequesterID, AgentRunID: a.AgentRunID, Kind: KindCommand, ResourceID: &p.ResourceID}
}

// canDecidePlan reports whether user may approve a command on the resource of every step of a.
func (e evaluator) canDecidePlan(a Approval, user uuid.UUID) bool {
	return len(a.Steps) > 0 && !slices.ContainsFunc(a.Steps, func(p PlanStep) bool { return !e.canDecide(stepApproval(a, p), user) })
}

// planPolicy is the first policy that governs a step of a.
func (e evaluator) planPolicy(a Approval) *uuid.UUID {
	for _, p := range a.Steps {
		if t, _ := e.terms(stepApproval(a, p)); t.PolicyID != uuid.Nil {
			return &t.PolicyID
		}
	}
	return nil
}

// planMail is the access_request email of plan a: its steps as "<resource>: <text>" lines, at most planMailMax bytes.
func (s *Service) planMail(e evaluator, a Approval) map[string]string {
	var lines strings.Builder
	var names []string
	for _, p := range a.Steps {
		lines.WriteString(p.Resource + ": " + p.Text + "\n")
		if !slices.Contains(names, p.Resource) {
			names = append(names, p.Resource)
		}
	}
	steps := lines.String()
	if len(steps) > planMailMax {
		steps = strings.ToValidUTF8(steps[:planMailMax], "")
	}
	return map[string]string{"url": s.RequestURL(a.ID), "requester": e.members[a.RequesterID].Login,
		"resource": strings.Join(names, ", "), "duration": formatDuration(a.Duration), "reason": a.Reason, "command": steps}
}

// attachSteps loads the steps of the plans among as.
func attachSteps(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, as []*Approval) error {
	byID := map[uuid.UUID]*Approval{}
	for _, a := range as {
		if a.Kind == KindPlan {
			byID[a.ID] = a
		}
	}
	if len(byID) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	rows, err := st.ListPlanSteps(ctx, dbq.ListPlanStepsParams{OrgID: orgID, ApprovalIds: ids})
	for _, r := range rows {
		a := byID[r.ApprovalID]
		a.Steps = append(a.Steps, PlanStep{Idx: int(r.Idx), ResourceID: r.ResourceID, Resource: r.ResourceName, Text: r.Text,
			SHA256: r.StepSha, Classes: r.Classes, Decision: r.Decision})
	}
	return err
}

// matchPlan finds the approved plan of a's run with a step that needed an
// approval for a's resource and text; ok is false for a person or none.
func matchPlan(ctx context.Context, st *dbq.Queries, a Approval) (_ Approval, ok bool, err error) {
	if a.AgentRunID == nil {
		return a, false, nil
	}
	row, err := st.MatchPlanStep(ctx, dbq.MatchPlanStepParams{OrgID: a.OrgID, AgentRunID: a.AgentRunID, ResourceID: *a.ResourceID,
		StepSha: a.CommandSHA256})
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	return Approval{ID: row.ID, OrgID: a.OrgID, RequesterID: a.RequesterID, Kind: KindPlan, AgentRunID: a.AgentRunID,
		ResourceID: a.ResourceID, Status: StatusApproved, ExpiresAt: row.ExpiresAt}, true, nil
}

// PlanCovers reports whether planID is an approved, unexpired plan of runID
// with a step that needed an approval on resourceID for the approval text
// whose SHA-256 is stepSHA. Command approvals never pass here.
func (s *Service) PlanCovers(ctx context.Context, orgID, planID, runID, resourceID uuid.UUID, stepSHA []byte) (bool, error) {
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) error {
		_, err := newStore(rd).MatchPlanStep(ctx, dbq.MatchPlanStepParams{OrgID: orgID, AgentRunID: &runID, ApprovalID: &planID,
			ResourceID: resourceID, StepSha: stepSHA})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
