package mcpserver

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	assert.Len(t, res.Tools, 6)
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
