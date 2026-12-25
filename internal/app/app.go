// Package app is the composition root of the werbot binary.
package app

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// serveOpts are what Run hands serve besides the config: the tunnel CA and
// the recording signer from bootstrap, the secret box it
// was opened with and, for --with-gateway, the environment of the embedded
// gateway. CIMDClient fetches client ID metadata documents and makes the
// upstream OAuth calls of mcp resources (nil: safehttp clients; tests trust
// local servers). LicenseKeys and OrgPlans come from Options.
type serveOpts struct {
	CA          *tlsca.CA
	Signer      *session.Signer
	Box         *secretbox.Box
	WithGateway bool
	Getenv      func(string) string
	CIMDClient  *http.Client
	LicenseKeys map[string]ed25519.PublicKey // trusted license issuers; nil trusts none
	OrgPlans    sdk.OrgPlans                 // nil: only a module adds a source
}

// serve runs the main HTTP server (and the metrics server when cfg.MetricsAddr
// is set), the gateway tunnel on cfg.GatewayAddr, the relay on
// cfg.InternalAddr, the NOTIFY listener, the license reloader, the River
// client with the background work of the licensed modules and, with
// o.WithGateway, the embedded gateway until ctx ends. Then it drains /readyz,
// lets the embedded gateway drain its sessions (it still needs the tunnel),
// closes the tunnel streams, stops the relay (its browser streams close and
// its replica row goes), shuts the HTTP servers down and stops River, each
// within 10s. The organization keys (s.Keys) end last.
func serve(ctx context.Context, cfg config.Config, logger *slog.Logger, pool *pgxpool.Pool, modules []sdk.Module, ui fs.FS, o serveOpts) error {
	turl, err := tunnelURL(cfg.PublicURL, cfg.GatewayAddr)
	if err != nil {
		return err
	}
	reg := poolMetrics(pool)
	s, err := newServices(ctx, cfg, pool, o.Box, o.CA, o.Signer, reg, logger)
	if err != nil {
		return err
	}
	defer s.Keys.Close() // after everything below stopped
	if err := loadLicenses(ctx, cfg, pool, s, o.LicenseKeys, logger); err != nil {
		return err
	}
	if err := s.Plans.SetSource(o.OrgPlans); err != nil { // before Init of the modules; nil sets none
		return err
	}
	r, err := buildRoutes(ctx, cfg, pool, modules, ui, o, s, turl, reg, logger)
	if err != nil {
		return err
	}
	defer r.host.Close() // after everything below stopped
	defer func() { _ = r.mcp.Close() }()
	servers := newServers(cfg, r.handler, reg)
	l, err := listen(servers, cfg, s, o)
	if err != nil {
		return err
	}
	defer l.closeSSH() // also when the embedded gateway never served on it
	// pctx ends the tunnel, the NOTIFY listener, the license reloader and the
	// module background work, after the embedded gateway drained (its
	// EndSession calls need the tunnel) or when a server fails.
	pctx, pcancel := context.WithCancel(context.WithoutCancel(ctx))
	defer pcancel()
	hub := tunnel.NewHub()
	licensing, err := startBackground(ctx, pctx, r.host, s, hub)
	if err != nil {
		closeAll(append(l.http, l.gateway, l.relay))
		return err
	}
	errc := make(chan error, len(servers)+1) // and the relay's
	for i, srv := range servers {
		go func() { errc <- srv.Serve(l.http[i]) }()
	}
	plane := make(chan error, 1)
	go func() { plane <- runGatewayPlane(pctx, l.gateway, cfg, s, hub, reg, logger) }()
	relayDone := startRelay(pctx, s.Relay, l.relay, errc)
	listening := listenNotify(pctx, pool, hub, s.Plans, s.Policy.ReloadGeoIP, s.Licenses.Changed, r.keys.Reload, orgReplica{s.Keys, s.Stores}, r.subs, logger)
	resealing := startReseal(pctx, s)
	gctx, gcancel := context.WithCancel(ctx)
	defer gcancel()
	embedded := make(chan error, 1)
	if o.WithGateway {
		go func() {
			embedded <- embeddedGateway(gctx, cfg, o.Getenv, l.ssh, pool, modules, s.Gateways, reg, logger)
		}()
	}
	logger.Info("server started", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr, "gateway_addr", cfg.GatewayAddr,
		"with_gateway", o.WithGateway)

	run := &running{servers: servers, errc: errc, plane: plane, embedded: embedded, relayDone: relayDone, listening: listening,
		licensing: licensing, resealing: resealing, hub: hub, embeddedDone: !o.WithGateway}
	err = run.wait(ctx)
	r.draining.Store(true)
	gcancel()
	run.stop(ctx, pcancel, s, cfg.GatewayAddr, logger)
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
