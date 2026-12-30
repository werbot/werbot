package mcpserver

import (
	"context"
	"encoding/json"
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
			"steps it did not cover ask for approval as usual, and steps marked deny will still be refused, except a request " +
			"whose body decides its class: sent by itself with http_request it can ask for its own approval."}, s.proposePlan, hidePlanArgs)
}

type planStepInput struct {
	Resource string       `json:"resource" jsonschema:"the resource name"`
	Command  string       `json:"command,omitempty" jsonschema:"the command of an ssh_exec step; set exactly one of command, query and request"`
	Query    string       `json:"query,omitempty" jsonschema:"the statement of a db_query step; set exactly one of command, query and request"`
	Request  *planRequest `json:"request,omitempty" jsonschema:"the request of an http_request step; set exactly one of command, query and request"`
}

type planRequest struct {
	Method     string `json:"method" jsonschema:"the HTTP method in upper case"`
	Path       string `json:"path" jsonschema:"the path with the whole query, as the request will send it"`
	BodySHA256 string `json:"body_sha256,omitempty" jsonschema:"lower-case hex SHA-256 of the exact body bytes; empty without a body"`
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

var errStepText = errors.New("each step sets exactly one of command, query and request")

// proto is the step for the server: its text or its request.
func (st planStepInput) proto() (*werbotv1.PlanStep, error) {
	r := st.Request
	switch {
	case r != nil && st.Command == "" && st.Query == "":
		return &werbotv1.PlanStep{Resource: st.Resource,
			Request: &werbotv1.PlanRequest{Method: r.Method, Path: r.Path, BodySha256: r.BodySHA256}}, nil
	case r == nil && (st.Command == "") != (st.Query == ""):
		return &werbotv1.PlanStep{Resource: st.Resource, Text: st.Command + st.Query}, nil
	}
	return nil, errStepText
}

// maxStepText is the size of a step's text that even a record too long keeps:
// its hash and size take about as much.
const maxStepText = 128

// hidePlanArgs makes the arguments of propose_plan what the transcript keeps:
// the queries of request steps masked by key and, in a record that would be
// too long, the long texts of the steps as hash and size, else all the steps as
// hash, size and count.
func hidePlanArgs(args map[string]any) {
	steps, _ := args["steps"].([]any)
	for _, st := range steps {
		if r := stepRequest(st); r != nil {
			path, _ := r["path"].(string)
			r["path"] = hideQuery(path)
		}
	}
	if recordFits(args) {
		return
	}
	for _, st := range steps {
		step, _ := st.(map[string]any)
		digestLong(step, "command")
		digestLong(step, "query")
		digestLong(stepRequest(st), "path")
	}
	if !recordFits(args) {
		digest(args, "steps")
		args["steps_count"] = len(steps)
	}
}

// stepRequest is the request of the decoded step st, nil without one.
func stepRequest(st any) map[string]any {
	step, _ := st.(map[string]any)
	r, _ := step["request"].(map[string]any)
	return r
}

// digestLong is digest of a text longer than maxStepText.
func digestLong(args map[string]any, key string) {
	if s, _ := args[key].(string); len(s) > maxStepText {
		digest(args, key)
	}
}

// recordFits reports arguments the server takes in a record.
func recordFits(args map[string]any) bool {
	raw, _ := json.Marshal(args) // decoded JSON encodes
	return len(raw) <= maxRecorded
}

// proposePlan asks one approval for the steps of the run.
func (s *server) proposePlan(ctx context.Context, in planInput) (planOutput, string, error) {
	if _, err := mustRun(ctx); err != nil {
		return planOutput{}, "", err
	}
	req := &werbotv1.ProposePlanRequest{Reason: in.Reason}
	for _, st := range in.Steps {
		step, err := st.proto()
		if err != nil {
			return planOutput{}, "", err
		}
		req.Steps = append(req.Steps, step)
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
