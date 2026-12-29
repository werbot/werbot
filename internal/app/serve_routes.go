package app

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/deploy"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/mcpremote"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/version"
	"github.com/werbot/werbot/internal/supportaccess"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/usage"
	"github.com/werbot/werbot/sdk"
)

// routes is what serve mounts before it listens: the main server's handler,
// the /readyz drain flag, the OAuth keys (NOTIFY reloads them), the remote
// MCP endpoint (serve closes it when it returns), the module host and the
// module subscriptions.
type routes struct {
	handler  http.Handler
	draining *atomic.Bool
	keys     *oauth.Keys
	mcp      *mcpremote.Endpoint
	host     *hostmodules.Host
	subs     *subscriptions
	bearer   identity.BearerVerifier // access tokens of app sessions (the tunnel's RedeemAppCode)
}

// poolMetrics is serve's metrics registry with the database pool gauges and
// the system transaction counters.
func poolMetrics(pool *pgxpool.Pool) *metrics.Registry {
	reg := metrics.NewRegistry()
	dbx.Instrument(reg)
	reg.GaugeFunc("werbot_db_pool_acquired_conns", "Database pool connections in use.",
		func() int64 { return int64(pool.Stat().AcquiredConns()) })
	reg.GaugeFunc("werbot_db_pool_total_conns", "Database pool connections open.",
		func() int64 { return int64(pool.Stat().TotalConns()) })
	return reg
}

// clientLimits are the times for a client that is slow. A tool call of /mcp may bring a
// file, every other body is small. The download of an export has a longer limit of its own.
var clientLimits = httpserver.Limits{Body: time.Minute, Gap: 30 * time.Second, Answer: 2 * time.Minute,
	Steady: func(r *http.Request) bool { return r.URL.Path == mcpPath }}

// handlerOptions are the options of every public Connect handler.
func handlerOptions(s *services, logger *slog.Logger) connect.HandlerOption {
	return connect.WithHandlerOptions(
		// GuardSettings comes first, as an answer of orglife.Gate, and
		// RequireFreshMFA last: agent tokens keep RestrictAgentTokens'
		// answers, and no factor is asked for a change GuardSharedAccount refuses.
		connect.WithInterceptors(orglife.GuardSettings(), validate.NewInterceptor(), answerErrors(logger), agentic.RestrictAgentTokens(s.Agents),
			identity.GuardSharedAccount(s.Identity), identity.RequireFreshMFA(freshMFAProcedures())),
		connect.WithReadMaxBytes(1<<20), // public RPCs: no body is read past 1 MiB
	)
}

// planFrozen reports whether the plan of orgID is frozen, by the last answer of
// the source of plans; a plan that is not known freezes nothing.
func (s *services) planFrozen(ctx context.Context, orgID uuid.UUID) bool {
	plan, _ := s.Plans.Get(ctx, orgID)
	return plan.State == sdk.PlanFrozen
}

// buildRoutes mounts every route of the main server on a new mux, behind the
// gates for inactive and frozen organizations and for support access. On an error
// after the remote MCP endpoint exists it closes the endpoint.
func buildRoutes(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, modules []sdk.Module, ui fs.FS, o serveOpts,
	s *services, turl string, reg *metrics.Registry, logger *slog.Logger) (routes, error) {
	opts := handlerOptions(s, logger)
	r := routes{draining: &atomic.Bool{}, subs: &subscriptions{}}
	mux := http.NewServeMux()
	mountCore(mux, cfg, pool, len(modules) > 0, s, r.draining, opts)
	var err error
	if r.keys, err = oauth.LoadKeys(ctx, pool, o.Box, s.registries.KeyStores); err != nil {
		return routes{}, err
	}
	bearer, err := mountOAuth(mux, cfg, pool, r.keys, o.CIMDClient, s, oauthAgents{s.Agents, logger}, opts)
	if err != nil {
		return routes{}, err
	}
	idp := newSAMLProvider(cfg, s)
	mountApps(mux, s, bearer, idp, opts)
	mux.Handle("/saml/", idp.Handler())
	support := supportaccess.Gate(mux, hostmodules.SupportProcedures(protoregistry.GlobalFiles, protoregistry.GlobalTypes),
		s.Sessions.RecordedSession, s.Sessions.SupportLeft, pool, logger)
	gated := orglife.Gate(support, hostmodules.MutatingProcedures(protoregistry.GlobalFiles, protoregistry.GlobalTypes), s.planFrozen, logger)
	signedIn := supportaccess.Recheck(agentRoutes(gated), identity.StillSignedIn(s.Identity, bearer), logger)
	api, err := crossOrigin(cfg, identity.Middleware(s.Identity, bearer)(s.limitRequests(signedIn, reg)))
	if err != nil {
		return routes{}, err
	}
	s.MCP = mcpCreds{up: mountMCPProxy(mux, cfg, s, o.CIMDClient, opts), keys: r.keys, issuer: cfg.PublicURL, webURL: cfg.WebURL}
	s.Credential.WorkloadIssuer = s.MCP.workloadIssuer()
	mcp, resourceMeta := newMCPRemote(cfg, pool, s, bearer, reg, logger)
	mux.Handle("/.well-known/oauth-protected-resource", resourceMeta)
	mux.Handle("/.well-known/oauth-protected-resource"+mcpPath, resourceMeta)
	// Enroll returns the pool's private host key: opts log no bodies, only
	// the masked cause of CodeInternal.
	gw := inventory.NewGatewayRPC(s.Gateways, turl)
	mux.Handle(werbotv1connect.NewGatewayServiceHandler(gw, opts))
	mux.Handle(werbotv1connect.NewGatewayEnrollServiceHandler(gw, opts, s.holdEnroll()))
	if r.host, err = initModules(ctx, mux, pool, s, modules, r.subs, reg, cfg.AuditRetention, cfg.SafeHTTPAllow, logger); err != nil {
		_ = mcp.Close()
		return routes{}, err
	}
	if cfg.WebEmbedded {
		mux.Handle("/", httpserver.SPA(ui))
	} else {
		mux.Handle("/", http.NotFoundHandler())
	}
	r.mcp, r.bearer = mcp, bearer
	r.handler = httpserver.Pace(clientip.Middleware(cfg.TrustedProxies)(withMCP(mcp, s.warnUndelivered(api))), clientLimits)
	return r, nil
}

// mountCore mounts the health probes, the gateway install script, the core
// Connect services, the services' own routes and the relay's WebSockets.
func mountCore(mux *http.ServeMux, cfg config.Config, pool *pgxpool.Pool, enterprise bool, s *services, draining *atomic.Bool,
	opts connect.HandlerOption) {
	idh := identity.NewHandler(s.Identity)
	uses := usage.NewService(pool, limits.WindowDays)
	mux.Handle("/healthz", httpserver.Health())
	mux.Handle("/readyz", httpserver.Ready(pool.Ping, draining))
	// no method: POST would reach the SPA on "/"
	mux.Handle("/install.sh", installScriptHandler(cfg.WebURL, installVersion(version.Version, enterprise), deploy.PackageKey))
	mux.Handle(werbotv1connect.NewSystemServiceHandler(system.New(system.Config{GeoIPURL: cfg.GeoIPURL, Enterprise: enterprise,
		Licenses: s.Licenses, LLMConfigured: s.llmConfigured, OrgPlan: s.orgPlan(pool, uses),
		Outbound: s.outbound, GatewaysLeft: system.Installation{Pool: pool}.GatewaysLeft}), opts))
	mux.Handle(werbotv1connect.NewUsageServiceHandler(uses, opts))
	mux.Handle(werbotv1connect.NewLicenseServiceHandler(system.NewLicenseHandler(s.Licenses), opts))
	mux.Handle(werbotv1connect.NewAuthServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewProfileServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewSSHKeyServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewMemberServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewTeamServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewMFAServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewMFAChallengeServiceHandler(idh, opts))
	s.mount(mux, opts)
	ws := s.Relay.WebSocketHandler() // inside identity.Middleware, agentRoutes and the gate, like every route of mux
	mux.Handle("GET /api/terminal", ws)
	mux.Handle("GET /api/sessions/{id}/live", ws)
	mux.Handle("GET /api/sessions/{id}/moderate", ws)
	mux.Handle("GET /v1/ssh/{pool_id}", liveRuns(s.Agents, s.Logger, s.Relay.SSHHandler()))
}
