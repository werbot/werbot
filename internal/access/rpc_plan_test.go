package access_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestProposePlanRPC: a run token proposes a plan and gets its id, url and
// evaluated steps; a person's session is PermissionDenied, an ended run
// FailedPrecondition. GetRequest returns the plan with its steps.
func TestProposePlanRPC(t *testing.T) {
	e := newPlanEnv(t)
	h := access.NewPlanHandler(e.svc)
	ctx := principal.With(bg, e.p)
	steps := []*werbotv1.PlanStep{{Resource: "web", Text: "ls"}, {Resource: "web", Text: "make deploy"}}

	res, err := h.ProposePlan(ctx, connect.NewRequest(&werbotv1.ProposePlanRequest{Reason: "deploy", Steps: steps,
		Ttl: durationpb.New(30 * time.Minute)}))
	require.NoError(t, err)
	id := res.Msg.GetApprovalId()
	require.NotEmpty(t, id)
	assert.Equal(t, "https://werbot.test/activity/requests?id="+id, res.Msg.GetUrl())
	require.Len(t, res.Msg.GetSteps(), 2)
	assert.True(t, proto.Equal(&werbotv1.PlanStep{Resource: "web", Text: "make deploy", Classes: []string{"write"}, Decision: "approval"},
		res.Msg.GetSteps()[1]))

	got, err := access.NewAccessRequestHandler(e.svc).GetRequest(ctx, connect.NewRequest(&werbotv1.GetRequestRequest{Id: id}))
	require.NoError(t, err)
	assert.Equal(t, "plan", got.Msg.GetRequest().GetKind())
	assert.Len(t, got.Msg.GetRequest().GetSteps(), 2)
	assert.Equal(t, 30*time.Minute, got.Msg.GetRequest().GetDuration().AsDuration())

	none, err := h.ProposePlan(ctx, connect.NewRequest(&werbotv1.ProposePlanRequest{Steps: steps[:1]}))
	require.NoError(t, err)
	assert.Empty(t, none.Msg.GetApprovalId(), "nothing to approve")
	assert.Empty(t, none.Msg.GetUrl())

	_, err = h.ProposePlan(principal.With(bg, e.f.Principal(e.f.MemberID)), connect.NewRequest(&werbotv1.ProposePlanRequest{Steps: steps}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a person's session")
	_, err = h.ProposePlan(bg, connect.NewRequest(&werbotv1.ProposePlanRequest{Steps: steps}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "no principal")

	_, err = e.pool.Exec(bg, "UPDATE agent_run SET status = 'ended', ended_at = now() WHERE id = $1", e.run)
	require.NoError(t, err)
	_, err = h.ProposePlan(ctx, connect.NewRequest(&werbotv1.ProposePlanRequest{Steps: steps}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "ended run")
}

// agentLike embeds the unimplemented AgentService as agentic.Handler does.
type agentLike struct {
	werbotv1connect.UnimplementedAgentServiceHandler
}

// TestPlanHandlerComposition: PlanHandler embeds nothing, so composed with a
// handler that embeds the unimplemented AgentService (agentic.Handler) the
// shallower ProposePlan of PlanHandler serves the call (Ruling G21).
func TestPlanHandlerComposition(t *testing.T) {
	e := newPlanEnv(t)
	var h werbotv1connect.AgentServiceHandler = struct {
		*agentLike
		*access.PlanHandler
	}{&agentLike{}, access.NewPlanHandler(e.svc)}
	res, err := h.ProposePlan(principal.With(bg, e.p), connect.NewRequest(&werbotv1.ProposePlanRequest{
		Steps: []*werbotv1.PlanStep{{Resource: "web", Text: "make deploy"}}}))
	require.NoError(t, err)
	assert.NotEmpty(t, res.Msg.GetApprovalId())
	_, err = h.GetRun(context.Background(), connect.NewRequest(&werbotv1.GetRunRequest{}))
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "the rest stays with the embedded handler")
}
