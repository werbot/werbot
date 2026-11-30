package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/mcpremote"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/rate"
)

// mcpPath is the remote MCP endpoint.
const mcpPath = "/mcp"

// newMCPRemote is the remote MCP endpoint of s on cfg.PublicURL and its
// protected resource metadata: MCP tokens of p, runs per client session,
// the relay's internal entry and the server API in process (remoteAPI).
func newMCPRemote(cfg config.Config, pool *pgxpool.Pool, s *services, p *oauth.Provider, reg *metrics.Registry, logger *slog.Logger) (*mcpremote.Endpoint, http.Handler) {
	mc := mcpremote.Config{PublicURL: cfg.PublicURL, WebURL: cfg.WebURL, Metrics: reg,
		Allow: func(ctx context.Context, key string, limit int, window time.Duration) (bool, error) {
			return rate.AllowAsync(ctx, pool, key, limit, window)
		}}
	return mcpremote.Handler(mc, mcpVerifier{p}, mcpRuns{s.Agents, s.Identity}, s.Relay, remoteAPI(s, logger), logger),
		mcpremote.ResourceMetadataHandler(mc)
}

// withMCP serves exactly /mcp with mcp and every other path with inner. The
// endpoint checks its own Bearer tokens, so its requests never reach
// identity.Middleware and agentRoutes inside inner.
func withMCP(mcp, inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == mcpPath {
			mcp.ServeHTTP(w, r)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// mcpVerifier verifies the MCP access tokens of /mcp (aud exactly the MCP
// resource, an agent, no run); API and run tokens never pass.
type mcpVerifier struct{ p *oauth.Provider }

func (v mcpVerifier) VerifyAccessToken(ctx context.Context, raw string) (mcpremote.Token, error) {
	c, err := v.p.VerifyMCPAccessToken(ctx, raw)
	if err != nil {
		return mcpremote.Token{}, err
	}
	return mcpremote.Token{OrgID: c.OrgID, UserID: c.UserID, CLISessionID: c.CLISessionID, AgentID: *c.AgentID,
		Audience: c.Audience, ClientKind: c.ClientKind, Scopes: c.Scopes, Expiry: c.Expiry}, nil
}

// mcpRuns finds or starts the run of an MCP client session and reads its
// sponsor's role, which a sponsor who left the organization no longer has:
// the live run's read carries it; a new run, or a sponsor no longer a
// member, reads it from identity (ErrNotFound for an ex-member).
type mcpRuns struct {
	agents *agentic.Service
	ids    *identity.Service
}

func (r mcpRuns) RunForSession(ctx context.Context, orgID, cliSessionID uuid.UUID, client string) (mcpremote.RunInfo, error) {
	run, err := r.agents.RunForSession(ctx, orgID, cliSessionID, client)
	if err != nil {
		return mcpremote.RunInfo{}, err
	}
	role := run.SponsorRole
	if role == "" {
		if role, err = r.ids.Membership(ctx, orgID, run.SponsorID); err != nil {
			return mcpremote.RunInfo{}, err
		}
	}
	return mcpremote.RunInfo{RunID: run.ID, Role: role}, nil
}

// mcpDomains is the CIMD client domain list of an organization
// (oauth.NewCIMDResolver); a failed settings read is an error, so the
// resolver refuses the client rather than accept any.
func mcpDomains(ids *identity.Service) func(ctx context.Context, orgID uuid.UUID) ([]string, error) {
	return func(ctx context.Context, orgID uuid.UUID) ([]string, error) {
		set, err := ids.Settings(ctx, orgID)
		if err != nil {
			return nil, err
		}
		return set.MCPAllowedClientDomains, nil
	}
}
