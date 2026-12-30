package access

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// StepEval is what the policy says of a step now: its approval text (a
// command as given, a query or request in the gateway's canonical form),
// classes and decision.
type StepEval struct {
	Text     string
	Classes  []string
	Decision string
}

// PlanEvaluator begins the evaluation of a plan of p: it decides every step on
// the state of the policy at that moment, read and compiled once.
type PlanEvaluator interface {
	BeginPlan(ctx context.Context, p principal.Principal) (StepEvaluator, error)
}

// StepEvaluator evaluates the steps of one plan, one after another, as the
// gateway would. A resource the agent cannot reach is apperr.ErrNotFound: the
// plan then refuses it as an unknown name, telling nothing about it.
type StepEvaluator interface {
	EvaluateStep(ctx context.Context, resourceID uuid.UUID, text string) (StepEval, error)
	// EvaluateRequest is EvaluateStep of a request; a resource whose type has
	// no request steps is apperr.ErrInvalidArgument.
	EvaluateRequest(ctx context.Context, resourceID uuid.UUID, r PlanRequest) (StepEval, error)
}

// evaluateSteps evaluates every step on its resource; a name that is not a
// resource refuses the plan.
func (s *Service) evaluateSteps(ctx context.Context, p principal.Principal, in []PlanStepInput, res map[string]dbq.ResourcesByNameRow) ([]PlanStep, error) {
	eval, err := s.cfg.Plans.BeginPlan(ctx, p)
	if errors.Is(err, apperr.ErrNotFound) { // the agent has just gone: it reaches nothing
		return nil, invalid("unknown resource %q", in[0].Resource)
	}
	if err != nil {
		return nil, err
	}
	out := make([]PlanStep, len(in))
	for i, st := range in {
		r, ok := res[st.Resource]
		if !ok { // in its turn, so that its time is that of one out of reach
			return nil, invalid("unknown resource %q", st.Resource)
		}
		ev, err := st.evaluate(ctx, eval, r.ID)
		if errors.Is(err, apperr.ErrNotFound) {
			return nil, invalid("unknown resource %q", st.Resource)
		}
		if err != nil {
			return nil, err
		}
		if err := checkEval(ev, st.kind(r.Type)); err != nil {
			return nil, err
		}
		stepSHA := sha256.Sum256([]byte(ev.Text))
		out[i] = PlanStep{Idx: i, ResourceID: r.ID, Resource: r.Name, Text: ev.Text, SHA256: stepSHA[:],
			Classes: append([]string{}, ev.Classes...), Decision: ev.Decision}
	}
	return out, nil
}

// evaluate evaluates st on resource id.
func (st PlanStepInput) evaluate(ctx context.Context, eval StepEvaluator, id uuid.UUID) (StepEval, error) {
	if st.Request != nil {
		return eval.EvaluateRequest(ctx, id, *st.Request)
	}
	return eval.EvaluateStep(ctx, id, st.Text)
}

// kind says what st is on a resource of type typ.
func (st PlanStepInput) kind(typ string) string {
	switch {
	case st.Request != nil:
		return "request"
	case runsQueries(typ):
		return "query"
	}
	return "command"
}

// checkEval refuses a query or request step the gateway could never approve and
// an evaluation without text or decision.
func checkEval(ev StepEval, kind string) error {
	switch {
	case kind != "command" && len(ev.Text) > PlanMaxQueryText:
		return invalid("%s step exceeds %d bytes of approval text", kind, PlanMaxQueryText)
	case ev.Text == "":
		return errors.New("access: plan step evaluated without text")
	case ev.Decision != DecisionAllow && ev.Decision != DecisionApproval && ev.Decision != DecisionDeny:
		return fmt.Errorf("access: plan step evaluated as %q", ev.Decision)
	}
	return nil
}
