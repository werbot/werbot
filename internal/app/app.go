// Package app is the composition root of the werbot binary.
package app

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// serveOpts are what Run hands serve besides the config: the tunnel CA and
// the recording signer from bootstrap, the secret box it
// was opened with and, for --with-gateway, the environment of the embedded
// gateway. CIMDClient fetches client ID metadata documents and makes the
// upstream OAuth calls of mcp resources (nil: safehttp clients; tests trust
// local servers). LicenseKeys come from Options.
type serveOpts struct {
	CA          *tlsca.CA
	Signer      *session.Signer
	Box         *secretbox.Box
	WithGateway bool
	Getenv      func(string) string
	CIMDClient  *http.Client
	LicenseKeys map[string]ed25519.PublicKey // trusted license issuers; nil trusts none
}

// serve runs the main HTTP server (and the metrics server when cfg.MetricsAddr
// is set), the gateway tunnel on cfg.GatewayAddr, the relay on
// cfg.InternalAddr, the NOTIFY listener, the license reloader, the River
// client with the background work of the licensed modules and, with
// o.WithGateway, the embedded gateway until ctx ends. Then it drains /readyz,
// lets the embedded gateway drain its sessions (it still needs the tunnel),
// closes the tunnel streams, stops the relay (its browser streams close and
// its replica row goes), shuts the HTTP servers down and stops River, each
// within 10s.
func serve(ctx context.Context, cfg config.Config, logger *slog.Logger, pool *pgxpool.Pool, modules []sdk.Module, ui fs.FS, o serveOpts) error {
	turl, err := tunnelURL(cfg.PublicURL, cfg.GatewayAddr)
	if err != nil {
		return err
	}
	reg := metrics.NewRegistry()
	reg.GaugeFunc("werbot_db_pool_acquired_conns", "Database pool connections in use.",
		func() int64 { return int64(pool.Stat().AcquiredConns()) })
	reg.GaugeFunc("werbot_db_pool_total_conns", "Database pool connections open.",
		func() int64 { return int64(pool.Stat().TotalConns()) })

	s, err := newServices(ctx, cfg, pool, o.Box, o.CA, o.Signer, reg, logger)
	if err != nil {
		return err
	}
	if err := loadLicenses(ctx, cfg, pool, s, o.LicenseKeys, logger); err != nil {
		return err
	}
	idh := identity.NewHandler(s.Identity)
	opts := connect.WithHandlerOptions(
		// RequireFreshMFA comes last: agent tokens keep RestrictAgentTokens' answers.
		connect.WithInterceptors(validate.NewInterceptor(), logInternalErrors(logger), agentic.RestrictAgentTokens(s.Agents),
			identity.RequireFreshMFA(freshMFAProcedures())),
		connect.WithReadMaxBytes(1<<20), // public RPCs: no body is read past 1 MiB
	)

	var draining atomic.Bool
	mux := http.NewServeMux()
	mux.Handle("/healthz", httpserver.Health())
	mux.Handle("/readyz", httpserver.Ready(pool.Ping, &draining))
	mux.Handle(werbotv1connect.NewSystemServiceHandler(system.New(system.Config{GeoIPURL: cfg.GeoIPURL, Enterprise: len(modules) > 0,
		Licenses: s.Licenses, LLMConfigured: s.llmConfigured}), opts))
	mux.Handle(werbotv1connect.NewLicenseServiceHandler(system.NewLicenseHandler(s.Licenses, s.Identity.RequireFirstOrgOwner), opts))
	mux.Handle(werbotv1connect.NewAuthServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewProfileServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewSSHKeyServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewMemberServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewTeamServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewMFAServiceHandler(idh, opts))
	mux.Handle(werbotv1connect.NewMFAChallengeServiceHandler(idh, opts))
	s.mount(mux, opts)
	ws := s.Relay.WebSocketHandler() // inside identity.Middleware and agentRoutes, like every route of mux
	mux.Handle("GET /api/terminal", ws)
	mux.Handle("GET /api/sessions/{id}/live", ws)
	mux.Handle("GET /api/sessions/{id}/moderate", ws)
	keys, err := oauth.LoadKeys(ctx, pool, o.Box, s.registries.KeyStores)
	if err != nil {
		return err
	}
	bearer, err := mountOAuth(mux, cfg, pool, keys, o.CIMDClient, s, oauthAgents{s.Agents, logger}, opts)
	if err != nil {
		return err
	}
	s.MCP = mcpCreds{up: mountMCPProxy(mux, cfg, s, o.CIMDClient, opts), keys: keys, issuer: cfg.PublicURL, webURL: cfg.WebURL}
	s.Credential.WorkloadIssuer = s.MCP.workloadIssuer()
	mcp, resourceMeta := newMCPRemote(cfg, pool, s, bearer, reg, logger)
	defer func() { _ = mcp.Close() }()
	mux.Handle("/.well-known/oauth-protected-resource", resourceMeta)
	mux.Handle("/.well-known/oauth-protected-resource"+mcpPath, resourceMeta)
	// Enroll returns the pool's private host key: opts log no bodies, only
	// the masked cause of CodeInternal.
	gw := inventory.NewGatewayRPC(s.Gateways, turl)
	mux.Handle(werbotv1connect.NewGatewayServiceHandler(gw, opts))
	mux.Handle(werbotv1connect.NewGatewayEnrollServiceHandler(gw, opts))
	subs := &subscriptions{}
	host, err := initModules(ctx, mux, pool, s, modules, subs, reg, cfg.AuditRetention, cfg.SafeHTTPAllow, logger)
	if err != nil {
		return err
	}
	if cfg.WebEmbedded {
		mux.Handle("/", httpserver.SPA(ui))
	} else {
		mux.Handle("/", http.NotFoundHandler())
	}

	servers := []*http.Server{httpserver.New(cfg.HTTPAddr, clientip.Middleware(cfg.TrustedProxies)(withMCP(mcp, identity.Middleware(s.Identity, bearer)(agentRoutes(mux)))))}
	if cfg.MetricsAddr != "" {
		mmux := http.NewServeMux()
		mmux.Handle("/metrics", reg.Handler())
		servers = append(servers, httpserver.New(cfg.MetricsAddr, mmux))
	}
	lns, err := httpserver.Listen(servers)
	if err != nil {
		return err
	}
	gln, err := net.Listen("tcp", cfg.GatewayAddr)
	if err != nil {
		closeAll(lns)
		return err
	}
	rln, err := s.Relay.Listen()
	if err != nil {
		closeAll(append(lns, gln))
		return fmt.Errorf("relay: %w", err)
	}
	var sln net.Listener // the embedded gateway's SSH listener: bound before /readyz like the others
	if o.WithGateway {
		if sln, err = listenEmbeddedSSH(o.Getenv); err != nil {
			closeAll(append(lns, gln, rln))
			return err
		}
		defer func() { _ = sln.Close() }() // also when the embedded gateway never served on it
	}
	// pctx ends the tunnel, the NOTIFY listener, the license reloader and the
	// module background work, after the embedded gateway drained (its
	// EndSession calls need the tunnel) or when a server fails.
	pctx, pcancel := context.WithCancel(context.WithoutCancel(ctx))
	defer pcancel()
	hub := tunnel.NewHub()
	licensing, err := startBackground(ctx, pctx, host, s, hub)
	if err != nil {
		closeAll(append(lns, gln, rln))
		return err
	}
	errc := make(chan error, len(servers)+1) // and the relay's
	for i, srv := range servers {
		go func() { errc <- srv.Serve(lns[i]) }()
	}
	plane := make(chan error, 1)
	go func() { plane <- runGatewayPlane(pctx, gln, cfg, s, hub, reg, logger) }()
	relayDone := startRelay(pctx, s.Relay, rln, errc)
	listening := listenNotify(pctx, pool, hub, s.Policy.ReloadGeoIP, s.Licenses.Changed, keys.Reload, subs, logger)
	gctx, gcancel := context.WithCancel(ctx)
	defer gcancel()
	embedded := make(chan error, 1)
	if o.WithGateway {
		go func() { embedded <- embeddedGateway(gctx, cfg, o.Getenv, sln, pool, modules, s.Gateways, reg, logger) }()
	}
	logger.Info("server started", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr, "gateway_addr", cfg.GatewayAddr,
		"with_gateway", o.WithGateway)

	planeDone, embeddedDone := false, !o.WithGateway
	select {
	case err = <-errc:
	case err = <-plane:
		planeDone = true
	case err = <-embedded:
		embeddedDone = true
		if err == nil && ctx.Err() == nil {
			err = errors.New("embedded gateway stopped")
		}
	case <-ctx.Done():
	}
	draining.Store(true)
	gcancel()
	if !embeddedDone {
		if gerr := <-embedded; gerr != nil {
			logger.Error("embedded gateway shutdown", "error", gerr)
		}
	}
	hub.Shutdown()
	pcancel()
	<-relayDone // its WebSockets closed and its row removed
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if serr := srv.Shutdown(sctx); serr != nil {
			logger.Error("server shutdown", "addr", srv.Addr, "error", serr)
		}
	}
	if !planeDone {
		if perr := <-plane; perr != nil {
			logger.Error("gateway tunnel shutdown", "addr", cfg.GatewayAddr, "error", perr)
		}
	}
	<-listening
	<-licensing
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer rcancel()
	if rerr := s.Jobs.Stop(rctx); rerr != nil {
		logger.Error("river stop", "error", rerr)
	}
	return err
}

func closeAll(lns []net.Listener) {
	for _, ln := range lns {
		_ = ln.Close()
	}
}

// logInternalErrors logs the masked cause of every CodeInternal response.
func logInternalErrors(logger *slog.Logger) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			res, err := next(ctx, req)
			logInternal(logger, req.Spec().Procedure, err)
			return res, err
		}
	}
}

// logInternal logs the masked cause of err when it is CodeInternal.
func logInternal(logger *slog.Logger, procedure string, err error) {
	if ce := (*connect.Error)(nil); errors.As(err, &ce) && ce.Code() == connect.CodeInternal {
		logger.Error("rpc failed", "procedure", procedure, "err", errors.Unwrap(ce.Unwrap()))
	}
}
