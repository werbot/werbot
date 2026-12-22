package tunnel

import (
	"context"

	"connectrpc.com/connect"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// startChild starts session s under its open parent. Its agent run is the
// parent's, for the module requirements too. The parent has the credentials:
// a child gets none, neither the primary nor the admin one.
func (h *Handler) startChild(ctx context.Context, g Gateway, s SessionStart) (*connect.Response[gatewayv1.StartSessionResponse], error) {
	run, err := h.d.Sessions.ParentRun(ctx, g.OrgID, g.InstanceID, s.UserID, s.ResourceID, *s.ParentID)
	if err != nil {
		return nil, h.fail(ctx, "parent session", err)
	}
	s.AgentRunID = run
	route, err := h.route(ctx, g, s)
	if err != nil {
		return nil, err
	}
	id, err := h.record(ctx, g, s)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&gatewayv1.StartSessionResponse{SessionId: id.String(), RequiredModules: route.required}), nil
}
