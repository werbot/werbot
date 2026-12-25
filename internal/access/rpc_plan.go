package access

import (
	"context"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// PlanHandler serves AgentService.ProposePlan. It embeds nothing: composed
// with the agentic handler, which embeds the unimplemented service, its
// ProposePlan is the shallower method and wins.
type PlanHandler struct{ svc *Service }

// NewPlanHandler returns the handler of ProposePlan.
func NewPlanHandler(s *Service) *PlanHandler { return &PlanHandler{svc: s} }

// ProposePlan asks one approval for the steps of the caller's agent run.
func (h *PlanHandler) ProposePlan(ctx context.Context, req *connect.Request[werbotv1.ProposePlanRequest]) (*connect.Response[werbotv1.ProposePlanResponse], error) {
	p, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	in := PlanInput{Reason: req.Msg.GetReason(), TTL: req.Msg.GetTtl().AsDuration()}
	for _, st := range req.Msg.GetSteps() {
		step := PlanStepInput{Resource: st.GetResource(), Text: st.GetText()}
		if r := st.GetRequest(); r != nil {
			step.Request = &PlanRequest{Method: r.GetMethod(), Path: r.GetPath(), BodySHA256: r.GetBodySha256()}
		}
		in.Steps = append(in.Steps, step)
	}
	a, err := h.svc.ProposePlan(ctx, p, in)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ProposePlanResponse{Steps: stepsToProto(a.Steps)}
	if a.ID != uuid.Nil {
		res.ApprovalId, res.Url = a.ID.String(), h.svc.RequestURL(a.ID)
	}
	return connect.NewResponse(res), nil
}

func stepsToProto(steps []PlanStep) []*werbotv1.PlanStep {
	out := make([]*werbotv1.PlanStep, len(steps))
	for i, st := range steps {
		out[i] = &werbotv1.PlanStep{Resource: st.Resource, Text: st.Text, Classes: st.Classes, Decision: st.Decision}
	}
	return out
}
