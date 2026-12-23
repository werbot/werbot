package app

import (
	"context"
	"fmt"
	"net/http"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/config"
)

// mountMCPProxy mounts upstream OAuth of mcp resources on mux: the client
// metadata document at WERBOT_PUBLIC_URL/oauth/mcp-client (beside the
// authorization server's /oauth/), the redirect URI at
// WERBOT_WEB_URL/api/mcp-upstream/callback (cookie session, as every route
// of mux runs inside identity.Middleware), MCPUpstreamService and
// MCPToolService (tool pins). It returns the upstream OAuth client, which
// also issues the access tokens of mcp sessions (mcpCreds). hc makes its
// HTTP calls (nil: safehttp).
func mountMCPProxy(mux *http.ServeMux, cfg config.Config, s *services, hc *http.Client, opts ...connect.HandlerOption) *credential.Upstream {
	u := credential.NewUpstream(s.Credential, mcpUpstreams{s.Inventory}, s.Policy,
		credential.UpstreamConfig{PublicURL: cfg.PublicURL, WebURL: cfg.WebURL, HTTPClient: hc})
	mux.Handle("GET /oauth/mcp-client", u.ClientMetadataHandler())
	mux.Handle("GET /api/mcp-upstream/callback", u.CallbackHandler())
	mux.Handle(werbotv1connect.NewMCPUpstreamServiceHandler(credential.NewMCPUpstreamHandler(u), opts...))
	mux.Handle(werbotv1connect.NewMCPToolServiceHandler(inventory.NewMCPToolHandler(s.Inventory, s.planFrozen), opts...))
	return u
}

// mcpUpstreams is the inventory as credential.MCPResources.
type mcpUpstreams struct{ inv *inventory.Service }

// MCPUpstream implements credential.MCPResources; a resource of another type is ErrNotFound.
func (m mcpUpstreams) MCPUpstream(ctx context.Context, orgID, resourceID uuid.UUID) (credential.MCPUpstream, error) {
	r, err := m.inv.Get(ctx, orgID, resourceID)
	if err != nil {
		return credential.MCPUpstream{}, err
	}
	up, ok := upstreamOf(r)
	if !ok {
		return credential.MCPUpstream{}, fmt.Errorf("mcp resource not found: %w", apperr.ErrNotFound)
	}
	return up, nil
}

// OAuthUpstreams implements credential.MCPResources.
func (m mcpUpstreams) OAuthUpstreams(ctx context.Context, orgID uuid.UUID) ([]credential.MCPUpstream, error) {
	rs, err := m.inv.List(ctx, orgID, nil)
	if err != nil {
		return nil, err
	}
	var out []credential.MCPUpstream
	for _, r := range rs {
		if up, ok := upstreamOf(r); ok && up.AuthMode == mcp.AuthOAuth {
			out = append(out, up)
		}
	}
	return out, nil
}

// upstreamOf reads an mcp resource; ok is false for any other type.
func upstreamOf(r inventory.Resource) (credential.MCPUpstream, bool) {
	c, ok := r.Config.(*mcpv1.Config)
	if r.Type != mcp.TypeName || !ok {
		return credential.MCPUpstream{}, false
	}
	return credential.MCPUpstream{ID: r.ID, Name: r.Name, URL: c.GetUrl(), AuthMode: c.GetAuthMode(),
		ClientID: c.GetOauthClientId(), Scopes: c.GetOauthScopes()}, true
}
