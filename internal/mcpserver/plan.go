package mcpserver

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// addPlanTool registers propose_plan.
func (s *server) addPlanTool() {
	addTool(s, &mcp.Tool{Name: "propose_plan", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
		Description: "Submit the whole plan before running steps; call run_status until the plan is no longer pending; " +
			"steps it did not cover ask for approval as usual, and steps marked deny will still be refused."}, s.proposePlan)
}

type planStepInput struct {
	Resource string `json:"resource" jsonschema:"the resource name"`
	Command  string `json:"command,omitempty" jsonschema:"the command of an ssh_exec step; set exactly one of command and query"`
	Query    string `json:"query,omitempty" jsonschema:"the statement of a db_query step; set exactly one of command and query"`
}

type planInput struct {
	Reason string          `json:"reason" jsonschema:"why the plan is needed"`
	Steps  []planStepInput `json:"steps" jsonschema:"the steps in the order they will run, 1 to 50"`
	TTL    string          `json:"ttl,omitempty" jsonschema:"how long the approved plan lasts, a Go duration from 1m to 1h; empty: 1h"`
}

type planStep struct {
	Resource string   `json:"resource"`
	Text     string   `json:"text"`
	Classes  []string `json:"classes,omitempty"`
	Decision string   `json:"decision"`
}

// planOutput is the result of propose_plan: status is pending_approval or not_required.
type planOutput struct {
	Status     string     `json:"status"`
	ApprovalID string     `json:"approval_id,omitempty"`
	URL        string     `json:"url,omitempty"`
	Steps      []planStep `json:"steps"`
}

var errStepText = errors.New("each step sets exactly one of command and query")

// proposePlan asks one approval for the steps of the run.
func (s *server) proposePlan(ctx context.Context, in planInput) (planOutput, string, error) {
	if _, err := mustRun(ctx); err != nil {
		return planOutput{}, "", err
	}
	req := &werbotv1.ProposePlanRequest{Reason: in.Reason}
	for _, st := range in.Steps {
		if (st.Command == "") == (st.Query == "") {
			return planOutput{}, "", errStepText
		}
		req.Steps = append(req.Steps, &werbotv1.PlanStep{Resource: st.Resource, Text: st.Command + st.Query})
	}
	if in.TTL != "" {
		d, err := time.ParseDuration(in.TTL)
		if err != nil {
			return planOutput{}, "", err
		}
		req.Ttl = durationpb.New(d)
	}
	res, err := s.api.Agents.ProposePlan(ctx, connect.NewRequest(req))
	if err != nil {
		return planOutput{}, "", err
	}
	out := planOutput{Status: "not_required", ApprovalID: res.Msg.GetApprovalId(), URL: res.Msg.GetUrl(), Steps: []planStep{}}
	for _, st := range res.Msg.GetSteps() {
		out.Steps = append(out.Steps, planStep{Resource: st.GetResource(), Text: st.GetText(), Classes: st.GetClasses(), Decision: st.GetDecision()})
	}
	if out.ApprovalID == "" {
		return out, "ok", nil
	}
	out.Status = "pending_approval"
	return out, "pending_approval", nil
}
