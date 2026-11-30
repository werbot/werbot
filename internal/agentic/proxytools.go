package agentic

import (
	"context"
	"encoding/json"
	"errors"

	"connectrpc.com/connect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// ProxyTool is an approved tool of an mcp resource that an agent may call
// through the Werbot MCP server: its pinned description and input schema,
// its classes, and whether a call needs an approval first.
type ProxyTool struct {
	Resource, Name, Description string
	InputSchema                 json.RawMessage
	Classes                     []string
	RequiresApproval            bool
}

// ProxyTools lists the proxy tools of an agent run principal by resource,
// then name (internal/app adapts inventory and policy).
type ProxyTools interface {
	ListProxyTools(ctx context.Context, p principal.Principal) ([]ProxyTool, error)
}

var errAgentTokenRequired = errors.New("agent token required")

// ListProxyTools lists the upstream tools the caller's agent may call (run
// tokens only).
func (h *Handler) ListProxyTools(ctx context.Context, _ *connect.Request[werbotv1.ListProxyToolsRequest]) (*connect.Response[werbotv1.ListProxyToolsResponse], error) {
	p, _, err := call(ctx, "")
	if err != nil {
		return nil, err
	}
	if p.AgentID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errAgentTokenRequired)
	}
	ts, err := h.proxy.ListProxyTools(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListProxyToolsResponse{Tools: make([]*werbotv1.ProxyTool, len(ts))}
	for i, t := range ts {
		res.Tools[i] = &werbotv1.ProxyTool{Resource: t.Resource, Name: t.Name, Description: t.Description,
			InputSchemaJson: string(t.InputSchema), Classes: t.Classes, RequiresApproval: t.RequiresApproval}
	}
	return connect.NewResponse(res), nil
}
