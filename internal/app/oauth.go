package app

import (
	"context"
	"net/http"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/mcpremote"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/safehttp"
)

// mountOAuth builds the CLI authorization server and mounts /oauth/,
// /.well-known/, OAuthConsentService, AgentProfileService, SettingsService,
// CLISessionService and CertService on mux, with or without the embedded UI. Tokens carry iss =
// WERBOT_PUBLIC_URL; consent and device pages live at WERBOT_WEB_URL. The
// provider verifies Bearer tokens for identity.Middleware; agents serves the
// agent token exchange. A refresh asks the user's IdPs first (idp.recheck).
// MCP clients authorize with a client ID metadata document (fetched by cimd,
// nil: safehttp) for the resource WERBOT_PUBLIC_URL/mcp, from the client
// domains of the organization's settings. Application clients are those of
// the applications of s (idpApps), their secrets sealed with s.Keys.
func mountOAuth(mux *http.ServeMux, cfg config.Config, pool *pgxpool.Pool, keys *oauth.Keys, cimd *http.Client, s *services, agents oauth.Agents, opts ...connect.HandlerOption) (*oauth.Provider, error) {
	ids := s.Identity
	if cimd == nil {
		cimd = safehttp.NewClient(oauth.CIMDFetchTimeout)
	}
	p, err := oauth.New(pool, keys, ids, agents, oauth.Config{Issuer: cfg.PublicURL, WebURL: cfg.WebURL,
		IdPCheck: func(ctx context.Context, orgID, userID uuid.UUID) error {
			return oidclogin.RecheckUser(ctx, s.IdPs, ids, s.OIDC, orgID, userID)
		},
		MCPResource: mcpremote.Resource(cfg.PublicURL), Clients: oauth.NewCIMDResolver(pool, cimd, mcpDomains(ids)),
		EndSessionRuns: s.Agents.EndSessionRuns, Apps: idpApps{s}, AppKeys: s.Keys})
	if err != nil {
		return nil, err
	}
	mux.Handle("/oauth/", p.Handler())
	mux.Handle("/.well-known/", p.Handler())
	mux.Handle(werbotv1connect.NewOAuthConsentServiceHandler(oauth.NewConsentHandler(p), opts...))
	mux.Handle(werbotv1connect.NewAgentProfileServiceHandler(oauth.NewAgentProfileHandler(p), opts...))
	idh := identity.NewHandler(ids)
	mux.Handle(werbotv1connect.NewSettingsServiceHandler(idh, opts...))
	mux.Handle(werbotv1connect.NewCLISessionServiceHandler(idh, opts...))
	mux.Handle(werbotv1connect.NewCertServiceHandler(idh, opts...))
	return p, nil
}
