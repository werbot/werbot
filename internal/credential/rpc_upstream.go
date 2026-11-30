package credential

import (
	"context"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// MCPUpstreamHandler serves werbot.v1.MCPUpstreamService to any member;
// agent tokens never reach it (agentic.RestrictAgentTokens).
type MCPUpstreamHandler struct{ u *Upstream }

// NewMCPUpstreamHandler returns the MCPUpstreamService handler of u.
func NewMCPUpstreamHandler(u *Upstream) *MCPUpstreamHandler { return &MCPUpstreamHandler{u} }

// subject returns the caller and the resource of a request.
func subject(ctx context.Context, resourceID string) (principal.Principal, uuid.UUID, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return p, uuid.Nil, err
	}
	id, err := uuid.Parse(resourceID)
	if err != nil {
		return p, uuid.Nil, invalid("resource_id must be a UUID")
	}
	return p, id, nil
}

// Connect starts the caller's authorization at the resource's authorization server.
func (h *MCPUpstreamHandler) Connect(ctx context.Context, req *connect.Request[werbotv1.ConnectRequest]) (*connect.Response[werbotv1.ConnectResponse], error) {
	p, id, err := subject(ctx, req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	u, err := h.u.Connect(ctx, p, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.ConnectResponse{AuthorizeUrl: u}), nil
}

// Disconnect deletes the caller's token for the resource.
func (h *MCPUpstreamHandler) Disconnect(ctx context.Context, req *connect.Request[werbotv1.DisconnectRequest]) (*connect.Response[werbotv1.DisconnectResponse], error) {
	p, id, err := subject(ctx, req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.u.Disconnect(ctx, p, id); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DisconnectResponse{}), nil
}

// ListConnections lists the oauth resources the caller may connect to.
func (h *MCPUpstreamHandler) ListConnections(ctx context.Context, _ *connect.Request[werbotv1.ListConnectionsRequest]) (*connect.Response[werbotv1.ListConnectionsResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	cs, err := h.u.ListConnections(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	out := make([]*werbotv1.MCPConnection, 0, len(cs))
	for _, c := range cs {
		m := &werbotv1.MCPConnection{ResourceId: c.ResourceID.String(), ResourceName: c.ResourceName, Connected: c.Connected, Scopes: c.Scopes}
		if c.ExpiresAt != nil {
			m.ExpiresAt = timestamppb.New(*c.ExpiresAt)
		}
		out = append(out, m)
	}
	return connect.NewResponse(&werbotv1.ListConnectionsResponse{Connections: out}), nil
}
