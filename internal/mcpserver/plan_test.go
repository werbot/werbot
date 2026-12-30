package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// planAgents is the fake API with a ProposePlan that records its requests
// and answers res.
type planAgents struct {
	*fakeAPI
	res *werbotv1.ProposePlanResponse
	err error

	mu  sync.Mutex
	got []*werbotv1.ProposePlanRequest
}

func (p *planAgents) ProposePlan(_ context.Context, req *connect.Request[werbotv1.ProposePlanRequest]) (*connect.Response[werbotv1.ProposePlanResponse], error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, req.Msg)
	if p.err != nil {
		return nil, p.err
	}
	return connect.NewResponse(p.res), nil
}

func (p *planAgents) requests() []*werbotv1.ProposePlanRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

// planBackend is a backend with p as the agent API.
func planBackend(p *planAgents) *fakeBackend {
	b := newFakeBackend(p.fakeAPI, nil)
	b.api.Agents = p
	return b
}

func TestProposePlanTool(t *testing.T) {
	p := &planAgents{fakeAPI: srvAPI(t), res: &werbotv1.ProposePlanResponse{ApprovalId: "p1", Url: "https://werbot.test/requests?id=p1",
		Steps: []*werbotv1.PlanStep{{Resource: "srv", Text: "ls", Classes: []string{"read"}, Decision: "allow"},
			{Resource: "db", Text: "-- database: app\nUPDATE t SET a = 1 WHERE id = 1", Classes: []string{"write"}, Decision: "approval"}}}}
	cs := connectServer(t, planBackend(p), ServerOptions{BeforeCall: withRun(uuid.New())})

	out := decode[planOutput](t, callTool(t, cs, "propose_plan", map[string]any{"reason": "deploy", "ttl": "30m",
		"steps": []map[string]any{{"resource": "srv", "command": "ls"}, {"resource": "db", "query": "UPDATE t SET a = 1 WHERE id = 1"}}}))
	assert.Equal(t, planOutput{Status: "pending_approval", ApprovalID: "p1", URL: "https://werbot.test/requests?id=p1", Steps: []planStep{
		{Resource: "srv", Text: "ls", Classes: []string{"read"}, Decision: "allow"},
		{Resource: "db", Text: "-- database: app\nUPDATE t SET a = 1 WHERE id = 1", Classes: []string{"write"}, Decision: "approval"}}}, out)
	got := p.requests()
	require.Len(t, got, 1)
	assert.Equal(t, "deploy", got[0].GetReason())
	assert.Equal(t, 30*time.Minute, got[0].GetTtl().AsDuration())
	require.Len(t, got[0].GetSteps(), 2)
	assert.Equal(t, "srv", got[0].GetSteps()[0].GetResource())
	assert.Equal(t, "ls", got[0].GetSteps()[0].GetText())
	assert.Equal(t, "UPDATE t SET a = 1 WHERE id = 1", got[0].GetSteps()[1].GetText())
	assert.Equal(t, "pending_approval", finishes(p.fakeAPI)[0].status)

	for name, steps := range map[string][]map[string]any{
		"command and query": {{"resource": "srv", "command": "ls", "query": "SELECT 1"}},
		"neither":           {{"resource": "srv"}},
	} {
		assert.Equal(t, errStepText.Error(), errText(t, callTool(t, cs, "propose_plan", map[string]any{"reason": "x", "steps": steps})), name)
	}
	assert.Contains(t, errText(t, callTool(t, cs, "propose_plan", map[string]any{"reason": "x", "ttl": "1x",
		"steps": []map[string]any{{"resource": "srv", "command": "ls"}}})), "duration")
	assert.Len(t, p.requests(), 1, "refused input reaches no API")

	p.mu.Lock()
	p.res = &werbotv1.ProposePlanResponse{Steps: []*werbotv1.PlanStep{{Resource: "srv", Text: "ls", Decision: "allow"}}}
	p.mu.Unlock()
	out = decode[planOutput](t, callTool(t, cs, "propose_plan", map[string]any{"reason": "x",
		"steps": []map[string]any{{"resource": "srv", "command": "ls"}}}))
	assert.Equal(t, planOutput{Status: "not_required", Steps: []planStep{{Resource: "srv", Text: "ls", Decision: "allow"}}}, out)
	assert.Nil(t, p.requests()[1].GetTtl(), "no ttl: the server default")

	res, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	assert.Len(t, res.Tools, 7)
}

// TestProposePlanRequestTool: a request step goes to the server as a request
// without a text; a step sets exactly one of command, query and request.
func TestProposePlanRequestTool(t *testing.T) {
	sum := strings.Repeat("0a", 32)
	p := &planAgents{fakeAPI: srvAPI(t), res: &werbotv1.ProposePlanResponse{ApprovalId: "p1", Steps: []*werbotv1.PlanStep{
		{Resource: "cloud", Text: "POST /api/x\nbody sha256: " + sum, Classes: []string{"write"}, Decision: "approval"}}}}
	cs := connectServer(t, planBackend(p), ServerOptions{BeforeCall: withRun(uuid.New())})
	request := map[string]any{"method": "POST", "path": "/api/x", "body_sha256": sum}

	out := decode[planOutput](t, callTool(t, cs, "propose_plan", map[string]any{"reason": "deploy", "steps": []map[string]any{
		{"resource": "cloud", "request": request}, {"resource": "cloud", "request": map[string]any{"method": "GET", "path": "/api/y"}}}}))
	assert.Equal(t, "pending_approval", out.Status)
	assert.Equal(t, []planStep{{Resource: "cloud", Text: "POST /api/x\nbody sha256: " + sum, Classes: []string{"write"}, Decision: "approval"}}, out.Steps)
	require.Len(t, p.requests(), 1)
	want := []*werbotv1.PlanStep{{Resource: "cloud", Request: &werbotv1.PlanRequest{Method: "POST", Path: "/api/x", BodySha256: sum}},
		{Resource: "cloud", Request: &werbotv1.PlanRequest{Method: "GET", Path: "/api/y"}}}
	for i, st := range p.requests()[0].GetSteps() {
		assert.True(t, proto.Equal(want[i], st), "step %d: %v", i, st)
	}

	for name, step := range map[string]map[string]any{
		"command and request": {"resource": "cloud", "command": "ls", "request": request},
		"query and request":   {"resource": "cloud", "query": "SELECT 1", "request": request},
	} {
		assert.Equal(t, errStepText.Error(), errText(t, callTool(t, cs, "propose_plan", map[string]any{"reason": "x", "steps": []map[string]any{step}})), name)
	}
	assert.Len(t, p.requests(), 1, "refused input reaches no API")
}

// planRecord proposes steps and returns the recorded arguments, which fit what
// the server takes, and the steps the server got.
func planRecord(t *testing.T, steps ...map[string]any) (map[string]any, []*werbotv1.PlanStep) {
	t.Helper()
	p := &planAgents{fakeAPI: srvAPI(t), res: &werbotv1.ProposePlanResponse{}}
	cs := connectServer(t, planBackend(p), ServerOptions{BeforeCall: withRun(uuid.New())})
	callTool(t, cs, "propose_plan", map[string]any{"reason": "deploy", "steps": steps})
	got := recorded(t, p.fakeAPI)
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(raw), 16<<10, "agentic.MaxToolArguments")
	assert.Equal(t, "deploy", got["reason"])
	if len(p.requests()) == 0 {
		return got, nil
	}
	return got, p.requests()[0].GetSteps()
}

// TestProposePlanTranscript: the record of a plan hides the values of
// secret-named query keys of its request steps, of a refused plan too; the
// server gets the whole path, which the approvers read.
func TestProposePlanTranscript(t *testing.T) {
	const secret = "rt-k2-plan-secret" //nolint:gosec // a synthetic marker
	path := "/x?a=1&access_token=" + secret + "&b"
	step := map[string]any{"resource": "cloud", "request": map[string]any{"method": "GET", "path": path}}
	hidden := map[string]any{"resource": "cloud", "request": map[string]any{"method": "GET", "path": "/x?a=1&access_token=[masked]&b"}}
	ls := map[string]any{"resource": "srv", "command": "ls"}

	got, sent := planRecord(t, ls, step)
	assert.Equal(t, []any{ls, hidden}, got["steps"])
	require.Len(t, sent, 2)
	assert.True(t, sent[1].GetRequest().GetPath() == path, "the server gets the value")

	got, sent = planRecord(t, map[string]any{"resource": "cloud", "command": "ls", "request": step["request"]})
	assert.Empty(t, sent, "a refused plan")
	assertHidden(t, got, secret)
}

// TestProposePlanRecordFits: a plan whose record would not fit is recorded
// with the hash and size of its long texts, or of all steps when that is too
// long still; the server gets the steps whole.
func TestProposePlanRecordFits(t *testing.T) {
	const secret = "rt-k2-plan-secret" //nolint:gosec // a synthetic marker
	long := "/" + strings.Repeat("a", 8<<10-1)
	request := func(path string) map[string]any {
		return map[string]any{"resource": "cloud", "request": map[string]any{"method": "GET", "path": path}}
	}
	sum := sha256.Sum256([]byte(long))
	short := map[string]any{"resource": "cloud", "request": map[string]any{"method": "GET",
		"path_sha256": hex.EncodeToString(sum[:]), "path_bytes": float64(len(long))}}

	got, sent := planRecord(t, request(long), request(long), request("/b"))
	assert.Equal(t, []any{short, short, request("/b")}, got["steps"])
	require.Len(t, sent, 3)
	assert.Equal(t, long, sent[0].GetRequest().GetPath())

	got, _ = planRecord(t, request(long))
	assert.Equal(t, []any{request(long)}, got["steps"], "a record that fits stays whole")

	got, sent = planRecord(t, map[string]any{"resource": "srv", "command": long}, map[string]any{"resource": "db", "query": long})
	assert.Equal(t, []any{map[string]any{"resource": "srv", "command_sha256": hex.EncodeToString(sum[:]), "command_bytes": float64(len(long))},
		map[string]any{"resource": "db", "query_sha256": hex.EncodeToString(sum[:]), "query_bytes": float64(len(long))}}, got["steps"])
	require.Len(t, sent, 2)
	assert.Equal(t, long, sent[1].GetText())

	many := make([]map[string]any, 50)
	for i := range many {
		many[i] = request("/?token=" + secret + "&" + strings.Repeat("a", 400))
		many[i]["resource"] = strings.Repeat("r", 200)
	}
	got, sent = planRecord(t, many...)
	assert.Nil(t, got["steps"])
	assert.Len(t, got["steps_sha256"], 64)
	assert.EqualValues(t, 50, got["steps_count"])
	assertHidden(t, got, secret)
	assert.Len(t, sent, 50)
}

// TestProposePlanToolNeedsRun: without a run propose_plan refuses before the API.
func TestProposePlanToolNeedsRun(t *testing.T) {
	p := &planAgents{fakeAPI: srvAPI(t), res: &werbotv1.ProposePlanResponse{}}
	cs := connectServer(t, planBackend(p), ServerOptions{})
	assert.Equal(t, errNoRun.Error(), errText(t, callTool(t, cs, "propose_plan", map[string]any{"reason": "x",
		"steps": []map[string]any{{"resource": "srv", "command": "ls"}}})))
	assert.Empty(t, p.requests())
}

// A plan the server cannot decide yet (its query classifier warming up) is
// a retryable tool error, never a not_required answer.
func TestProposePlanToolUnavailable(t *testing.T) {
	p := &planAgents{fakeAPI: srvAPI(t), err: connect.NewError(connect.CodeUnavailable,
		errors.New("query classifier is warming up or busy, try again later: unavailable"))}
	cs := connectServer(t, planBackend(p), ServerOptions{BeforeCall: withRun(uuid.New())})
	res := callTool(t, cs, "propose_plan", map[string]any{"reason": "x", "steps": []map[string]any{{"resource": "db", "query": "UPDATE t SET a = 1"}}})
	assert.Equal(t, "unavailable: query classifier is warming up or busy, try again later: unavailable", errText(t, res))
	assert.Nil(t, res.StructuredContent, "no plan answer")
}
