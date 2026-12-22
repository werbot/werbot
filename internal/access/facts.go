package access

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/sdk"
)

// stamp gives new approval a its id and creation time, which the policy
// context providers see before the INSERT stores them.
func stamp(a *Approval) {
	a.ID = uuid.Must(uuid.NewV7())
	a.CreatedAt = time.Now().Truncate(time.Microsecond)
}

// contextFor runs the active policy context providers on new approval a
// (stamped) with its facts, sets a.Risk and returns their attributes.
// Without an active provider it reads and calls nothing and returns nil.
func (s *Service) contextFor(ctx context.Context, a *Approval) (map[string]any, error) {
	pcs := s.activeContexts(ctx, a.OrgID)
	if len(pcs) == 0 {
		return nil, nil
	}
	view := a.sdk()
	if err := s.tx(ctx, a.OrgID, a.RequesterID, func(_ *dbq.Queries, tx pgx.Tx) error {
		return approvalFacts(ctx, dbq.New(tx), *a, &view)
	}); err != nil {
		return nil, err
	}
	attrs := contextAttrs(ctx, pcs, view)
	a.Risk = riskOf(attrs)
	return attrs, nil
}

// withRisk adds the risk of a to audit data d when it has one.
func withRisk(d map[string]any, a Approval) map[string]any {
	if a.Risk != nil {
		d["risk"] = *a.Risk
	}
	return d
}

// storedFacts sets the facts of stored approval row on out.
func storedFacts(ctx context.Context, tx pgx.Tx, row dbq.Approval, out *sdk.Approval) error {
	a, err := toApproval(row)
	if err != nil {
		return err
	}
	if err := attachSteps(ctx, newStore(tx), a.OrgID, []*Approval{&a}); err != nil {
		return err
	}
	return approvalFacts(ctx, dbq.New(tx), a, out)
}

// approvalFacts sets the facts of a (a plan with its steps) on out:
// classes, the labels of its resources (a plan: per step; a selector
// request: the selector) and the session.deny events of its requester in
// the 24 hours before its creation.
func approvalFacts(ctx context.Context, q *dbq.Queries, a Approval, out *sdk.Approval) error {
	ids := resourceIDs(a)
	rows, err := q.ResourceLabels(ctx, dbq.ResourceLabelsParams{OrgID: a.OrgID, Ids: ids})
	if err != nil {
		return err
	}
	labels := make(map[uuid.UUID]map[string]string, len(rows))
	for _, r := range rows {
		var l map[string]string
		if err := json.Unmarshal(r.Labels, &l); err != nil {
			return fmt.Errorf("access: labels of resource %s: %w", r.ID, err)
		}
		labels[r.ID] = l
	}
	out.Classes, out.ResourceLabels = a.Classes, nil
	for _, id := range ids {
		out.ResourceLabels = append(out.ResourceLabels, labels[id])
	}
	if a.Kind == KindPlan {
		out.Classes = planClasses(a.Steps)
	}
	if a.ResourceID == nil && len(a.Selector) > 0 {
		out.ResourceLabels = []map[string]string{a.Selector}
	}
	n, err := q.RecentDenials(ctx, dbq.RecentDenialsParams{OrgID: &a.OrgID, ActorUserID: &a.RequesterID, At: a.CreatedAt})
	out.RecentDenials = int(n)
	return err
}

// resourceIDs are the resources of a: one per step of a plan.
func resourceIDs(a Approval) []uuid.UUID {
	if a.Kind == KindPlan {
		ids := make([]uuid.UUID, len(a.Steps))
		for i, p := range a.Steps {
			ids[i] = p.ResourceID
		}
		return ids
	}
	if a.ResourceID != nil {
		return []uuid.UUID{*a.ResourceID}
	}
	return nil
}

// planClasses is the sorted union of the classes of steps.
func planClasses(steps []PlanStep) []string {
	var out []string
	for _, p := range steps {
		out = append(out, p.Classes...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
