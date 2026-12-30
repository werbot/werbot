// Package app is the composition root of the werbot binary.
package app

import (
	"context"
	"crypto/ed25519"
	"io/fs"
	"log/slog"
	"net"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/config"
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
// local servers). LicenseKeys and OrgPlans come from Options. Hold decides whether
// the server is held, Standing says why.
type serveOpts struct {
	CA          *tlsca.CA
	Signer      *session.Signer
	Box         *secretbox.Box
	WithGateway bool
	Getenv      func(string) string
	CIMDClient  *http.Client
	LicenseKeys map[string]ed25519.PublicKey         // trusted license issuers; nil trusts none
	OrgPlans    sdk.OrgPlans                         // nil: only a module adds a source
	Hold        func(context.Context) (*hold, error) // nil: the server acts from its start
	Standing    func() *system.Standing              // what Hold has found; nil: nobody compared
}

// serve runs the main HTTP server (and the metrics server when cfg.MetricsAddr
// is set), the gateway tunnel on cfg.GatewayAddr, the relay on
// cfg.InternalAddr, the NOTIFY listener, the license reloader, the River
// client with the background work of the licensed modules and, with
// o.WithGateway, the embedded gateway until ctx ends. When o.Hold holds the
// server, the River client, that work and the tunnel wait (hold). Then it drains /readyz,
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
	s.standing = o.Standing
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
	gctx, gcancel := context.WithCancel(ctx) // ends when serve begins to stop
	defer gcancel()
	hub := tunnel.NewHub()
	licensing, err := o.begin(gctx, pctx, r.host, s, hub, reg)
	if err != nil {
		closeAll(append(l.http, l.gateway, l.relay))
		return err
	}
	errc := make(chan error, len(servers)+1) // and the relay's
	for i, srv := range servers {
		go func() { errc <- srv.Serve(l.http[i]) }()
	}
	plane := make(chan error, 1)
	go func() { plane <- runGatewayPlane(pctx, l.gateway, cfg, s, r.bearer, hub, reg, logger) }()
	relayDone := startRelay(pctx, s.Relay, l.relay, errc)
	listening := listenNotify(pctx, pool, hub, s.Plans, s.Policy.ReloadGeoIP, s.Licenses.Changed, r.keys.Reload, orgReplica{s.Keys, s.Stores}, r.subs, logger)
	resealing := startReseal(pctx, s)
	embedded := make(chan error, 1)
	if o.WithGateway {
		go func() {
			embedded <- embeddedGateway(gctx, cfg, o.Getenv, l.ssh, pool, modules, s.Gateways, reg, logger)
		}()
	}
	logger.Info("server started", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr, "gateway_addr", cfg.GatewayAddr,
		"with_gateway", o.WithGateway)

	run := &running{servers: servers, errc: errc, plane: plane, embedded: embedded, relayDone: relayDone, listening: listening,
		licensing: licensing, resealing: resealing, hold: s.hold, hub: hub, embeddedDone: !o.WithGateway}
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
