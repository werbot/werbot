package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// connectCode is the Connect code of err; 0 for nil.
func connectCode(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	if err != nil {
		return connect.CodeUnknown
	}
	return 0
}

// The in-process API of the remote tools validates every request before its
// handler runs, as the RPC path's interceptor does: an invalid request is
// InvalidArgument even without a principal, a valid one reaches the handler,
// which asks for the principal.
func TestRemoteAgentAPIValidates(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	api := remoteAPI(s.d, slog.New(slog.DiscardHandler))
	ctx := context.Background()
	steps := []*werbotv1.PlanStep{{Resource: "srv", Text: "ls"}}
	for name, c := range map[string]struct {
		invalid, valid func() error
	}{
		"ProposePlan": {
			func() error {
				_, err := api.Agents.ProposePlan(ctx, connect.NewRequest(&werbotv1.ProposePlanRequest{}))
				return err
			},
			func() error {
				_, err := api.Agents.ProposePlan(ctx, connect.NewRequest(&werbotv1.ProposePlanRequest{Steps: steps}))
				return err
			}},
		"RecordToolCall": {
			func() error {
				_, err := api.Agents.RecordToolCall(ctx, connect.NewRequest(&werbotv1.RecordToolCallRequest{Tool: "Bad Tool"}))
				return err
			},
			func() error {
				_, err := api.Agents.RecordToolCall(ctx, connect.NewRequest(&werbotv1.RecordToolCallRequest{Tool: "ssh_exec"}))
				return err
			}},
		"FinishToolCall": {
			func() error {
				_, err := api.Agents.FinishToolCall(ctx, connect.NewRequest(&werbotv1.FinishToolCallRequest{Id: "x", Status: "ok"}))
				return err
			},
			func() error {
				_, err := api.Agents.FinishToolCall(ctx, connect.NewRequest(&werbotv1.FinishToolCallRequest{
					Id: "0190a3b4-0000-7000-8000-000000000001", Status: "ok"}))
				return err
			}},
		"GetRun": {
			func() error {
				_, err := api.Agents.GetRun(ctx, connect.NewRequest(&werbotv1.GetRunRequest{Id: "x"}))
				return err
			},
			func() error {
				_, err := api.Agents.GetRun(ctx, connect.NewRequest(&werbotv1.GetRunRequest{Id: "0190a3b4-0000-7000-8000-000000000001"}))
				return err
			}},
		"ListRequests": {
			func() error {
				_, err := api.Requests.ListRequests(ctx, connect.NewRequest(&werbotv1.ListRequestsRequest{Status: "nope"}))
				return err
			},
			func() error {
				_, err := api.Requests.ListRequests(ctx, connect.NewRequest(&werbotv1.ListRequestsRequest{Status: "pending"}))
				return err
			}},
		"CreateRequest": {
			func() error {
				_, err := api.Requests.CreateRequest(ctx, connect.NewRequest(&werbotv1.CreateRequestRequest{ResourceId: "x"}))
				return err
			},
			func() error {
				_, err := api.Requests.CreateRequest(ctx, connect.NewRequest(&werbotv1.CreateRequestRequest{
					ResourceId: "0190a3b4-0000-7000-8000-000000000001"}))
				return err
			}},
	} {
		assert.Equal(t, connect.CodeInvalidArgument, connectCode(c.invalid()), name+": invalid request")
		assert.Equal(t, connect.CodeUnauthenticated, connectCode(c.valid()), name+": the handler runs")
	}
	_, err := api.Resources.ListAccessibleResources(ctx, connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connectCode(err), "ListAccessibleResources: the handler runs")
}

// A tool call of the remote endpoint is recorded in process with source
// "server"; the RPC path keeps "client" whatever the client sends.
func TestToolCallSourceServer(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	agent := dbtest.Agent(t, s.pool, f.OrgID, f.MemberID, "claude")
	run := dbtest.AgentRun(t, s.pool, f.OrgID, agent, 10, 4)
	p := f.Principal(f.MemberID)
	p.AgentID, p.RunID = &agent, &run
	ctx := principal.With(context.Background(), p)
	api := remoteAPI(s.d, slog.New(slog.DiscardHandler))

	remote, err := api.Agents.RecordToolCall(ctx, connect.NewRequest(&werbotv1.RecordToolCallRequest{Tool: "ssh_exec"}))
	require.NoError(t, err)
	rpc, err := newAgentHandler(s.d).RecordToolCall(ctx, connect.NewRequest(&werbotv1.RecordToolCallRequest{Tool: "ssh_exec"}))
	require.NoError(t, err)
	source := func(id string) (src string) {
		require.NoError(t, s.pool.QueryRow(ctx, "SELECT source FROM agent_tool_call WHERE id = $1", id).Scan(&src))
		return src
	}
	assert.Equal(t, "server", source(remote.Msg.GetId()))
	assert.Equal(t, "client", source(rpc.Msg.GetId()))
}

// AgentService serves ProposePlan from access and every other method from
// agentic: a person's ProposePlan is the plan service's refusal, not
// Unimplemented.
func TestPlanHandlerComposition(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	ctx := principal.With(context.Background(), f.Principal(f.MemberID))
	h := newAgentHandler(s.d)
	_, err := h.ProposePlan(ctx, connect.NewRequest(&werbotv1.ProposePlanRequest{Steps: []*werbotv1.PlanStep{{Resource: "srv", Text: "ls"}}}))
	assert.Equal(t, connect.CodePermissionDenied, connectCode(err))
	_, err = h.ListAgents(ctx, connect.NewRequest(&werbotv1.ListAgentsRequest{}))
	require.NoError(t, err, "agentic serves the rest")
}
