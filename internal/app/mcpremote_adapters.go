package app

import (
	"context"
	"log/slog"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// agentHandler is AgentService: ProposePlan from access (PlanHandler embeds
// nothing, so its method is shallower than the unimplemented one agentic's
// handler embeds), every other method from agentic.
type agentHandler struct {
	*agentic.Handler
	*access.PlanHandler
}

var _ werbotv1connect.AgentServiceHandler = agentHandler{}

func newAgentHandler(s *services) agentHandler {
	return agentHandler{agentic.NewHandler(s.Agents, proxyTools{s.Inventory, s.Policy}), access.NewPlanHandler(s.Access)}
}

// resourceHandler is ResourceService, of the RPC path and of the remote MCP
// tools (remoteAPI) alike.
func (s *services) resourceHandler() *inventory.Handler {
	return inventory.NewHandler(s.Inventory, s.Credential, accessibleResources{s.Policy}, s.Gateways, s.Access)
}

// remoteAPI is the server API of the remote MCP tools, in process with the
// principal BeforeCall set: the handlers of the RPC path, each request
// validated first and each internal error logged, as their interceptors do.
// The run was checked by RunForSession, so RestrictAgentTokens is not
// repeated; a tool call is recorded with source "server".
func remoteAPI(s *services, logger *slog.Logger) mcpserver.AgentAPI {
	return mcpserver.AgentAPI{
		Resources: remoteResources{s.resourceHandler(), logger},
		Requests:  remoteRequests{access.NewAccessRequestHandler(s.Access), logger},
		Agents:    remoteAgents{newAgentHandler(s), s.Agents, logger},
	}
}

// inProcess runs f on req as an RPC handler: req is validated first
// (protovalidate, InvalidArgument) and the masked cause of an internal error
// is logged with procedure.
func inProcess[T any, PT interface {
	*T
	proto.Message
}, R any](ctx context.Context, logger *slog.Logger, procedure string, req *connect.Request[T],
	f func(context.Context, *connect.Request[T]) (*connect.Response[R], error)) (*connect.Response[R], error) {
	if err := protovalidate.Validate(PT(req.Msg)); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	res, err := f(ctx, req)
	logInternal(logger, procedure, err)
	return res, err
}

type remoteResources struct {
	h      *inventory.Handler
	logger *slog.Logger
}

func (r remoteResources) ListAccessibleResources(ctx context.Context, req *connect.Request[werbotv1.ListAccessibleResourcesRequest]) (*connect.Response[werbotv1.ListAccessibleResourcesResponse], error) {
	return inProcess(ctx, r.logger, werbotv1connect.ResourceServiceListAccessibleResourcesProcedure, req, r.h.ListAccessibleResources)
}

type remoteRequests struct {
	h      *access.RequestHandler
	logger *slog.Logger
}

func (r remoteRequests) CreateRequest(ctx context.Context, req *connect.Request[werbotv1.CreateRequestRequest]) (*connect.Response[werbotv1.CreateRequestResponse], error) {
	return inProcess(ctx, r.logger, werbotv1connect.AccessRequestServiceCreateRequestProcedure, req, r.h.CreateRequest)
}

func (r remoteRequests) ListRequests(ctx context.Context, req *connect.Request[werbotv1.ListRequestsRequest]) (*connect.Response[werbotv1.ListRequestsResponse], error) {
	return inProcess(ctx, r.logger, werbotv1connect.AccessRequestServiceListRequestsProcedure, req, r.h.ListRequests)
}

type remoteAgents struct {
	h      agentHandler
	agents *agentic.Service
	logger *slog.Logger
}

func (r remoteAgents) RecordToolCall(ctx context.Context, req *connect.Request[werbotv1.RecordToolCallRequest]) (*connect.Response[werbotv1.RecordToolCallResponse], error) {
	return inProcess(ctx, r.logger, werbotv1connect.AgentServiceRecordToolCallProcedure, req, r.recordToolCall)
}

// recordToolCall is AgentService.RecordToolCall with source "server": the
// call was seen by the server, not reported by a client.
func (r remoteAgents) recordToolCall(ctx context.Context, req *connect.Request[werbotv1.RecordToolCallRequest]) (*connect.Response[werbotv1.RecordToolCallResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	m := req.Msg
	id, err := r.agents.RecordToolCall(ctx, p, agentic.ToolCallInput{Tool: m.GetTool(), Arguments: m.GetArguments().AsMap(),
		Traceparent: m.GetTraceparent(), Source: "server"})
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.RecordToolCallResponse{Id: id.String()}), nil
}

func (r remoteAgents) FinishToolCall(ctx context.Context, req *connect.Request[werbotv1.FinishToolCallRequest]) (*connect.Response[werbotv1.FinishToolCallResponse], error) {
	return inProcess(ctx, r.logger, werbotv1connect.AgentServiceFinishToolCallProcedure, req, r.h.FinishToolCall)
}

func (r remoteAgents) GetRun(ctx context.Context, req *connect.Request[werbotv1.GetRunRequest]) (*connect.Response[werbotv1.GetRunResponse], error) {
	return inProcess(ctx, r.logger, werbotv1connect.AgentServiceGetRunProcedure, req, r.h.GetRun)
}

func (r remoteAgents) ProposePlan(ctx context.Context, req *connect.Request[werbotv1.ProposePlanRequest]) (*connect.Response[werbotv1.ProposePlanResponse], error) {
	return inProcess(ctx, r.logger, werbotv1connect.AgentServiceProposePlanProcedure, req, r.h.ProposePlan)
}

func (r remoteAgents) ListProxyTools(ctx context.Context, req *connect.Request[werbotv1.ListProxyToolsRequest]) (*connect.Response[werbotv1.ListProxyToolsResponse], error) {
	return inProcess(ctx, r.logger, werbotv1connect.AgentServiceListProxyToolsProcedure, req, r.h.ListProxyTools)
}
