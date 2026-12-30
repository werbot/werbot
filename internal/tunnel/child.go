package tunnel

import (
	"context"

	"connectrpc.com/connect"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// startChild starts session s under its open parent. Its agent run is the
// parent's, for the module requirements too. The parent has the credentials:
// a child gets none, neither the primary nor the admin one. Its reads have the place
// of those of any start (startCredentials), its recording begins after them.
func (h *Handler) startChild(ctx context.Context, g Gateway, s SessionStart) (*connect.Response[gatewayv1.StartSessionResponse], error) {
	var route routing
	err := h.reading(ctx, g.OrgID, person(g.OrgID, s.UserID), "start", func() (err error) {
		if _, err = h.ownResource(ctx, g, s.ResourceID); err != nil {
			return err
		}
		if s.AgentRunID, err = h.d.Sessions.ParentRun(ctx, g.OrgID, g.InstanceID, s.UserID, s.ResourceID, *s.ParentID); err != nil {
			return h.fail(ctx, "parent session", err)
		}
		route, err = h.route(ctx, g, s)
		return err
	})
	if err != nil {
		return nil, err
	}
	res, err := h.record(ctx, g, s)
	if err != nil {
		return nil, err
	}
	res.RequiredModules = route.required
	return connect.NewResponse(res), nil
}
