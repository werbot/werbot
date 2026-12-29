package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/platform/logging"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/tunnel"
)

// tunnelURL is the tunnel address handed to enrolled gateways: the host of
// publicURL with the port of gatewayAddr. A load balancer in front of the
// replicas must pass that port through at L4, since mTLS ends on the replica.
func tunnelURL(publicURL, gatewayAddr string) (string, error) {
	u, err := url.Parse(publicURL)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("WERBOT_PUBLIC_URL: want http(s)://host, got %q", publicURL)
	}
	_, port, err := net.SplitHostPort(gatewayAddr)
	if err != nil || port == "" {
		return "", fmt.Errorf("WERBOT_GATEWAY_ADDR: want [host]:port, got %q", gatewayAddr)
	}
	return "https://" + net.JoinHostPort(u.Hostname(), port), nil
}

// tunnelHosts are the SANs of this replica's tunnel certificate.
func tunnelHosts(publicURL string) []string {
	u, _ := url.Parse(publicURL) // validated by tunnelURL before serve binds anything
	return []string{u.Hostname(), "localhost", "127.0.0.1", "::1"}
}

// tunnelPing is how long a gateway's connection may be silent before the
// server pings it, and how long it then has to answer before the connection
// ends: a gateway whose machine or network is gone holds its streams no longer.
// Every gateway answers by itself, in the read loop of Go's HTTP/2 client. A
// variable for the tests.
var tunnelPing = 15 * time.Second

// tunnelHTTP2 pings a silent gateway (tunnelPing) and keeps a stream whose
// client stopped reading from blocking the other calls of its gateway: Go's
// defaults, 1 MiB per stream and per connection, let one such stream fill the
// connection. Here it holds at most 256 KiB, and the connection has room for
// 256 of them, more than the 250 streams Go serves at once on it. Go documents a
// smaller range (less than 4 MiB) for the connection but accepts this value, and
// TestTunnelReceiveWindows guards it. The gateway sizes the write buffer of
// each open stream by MaxReadFrameSize: 512 KiB at Go's default, 16 KiB here.
func tunnelHTTP2() *http.HTTP2Config {
	return &http.HTTP2Config{MaxReceiveBufferPerStream: 256 << 10, MaxReceiveBufferPerConnection: 64 << 20,
		MaxReadFrameSize: 16 << 10, SendPingTimeout: tunnelPing, PingTimeout: tunnelPing}
}

// runGatewayPlane serves TunnelService over mTLS (HTTP/2 only) on ln and runs
// the pool list ticker until ctx ends, then shuts the server down within 10s.
// Streams must be closed with hub.Shutdown first, or the shutdown waits for them.
func runGatewayPlane(ctx context.Context, ln net.Listener, cfg config.Config, s *services, bearer identity.BearerVerifier, hub *tunnel.Hub,
	reg *metrics.Registry, logger *slog.Logger) error {
	tlsCfg, err := s.CA.ServerTLS(tunnelHosts(cfg.PublicURL))
	if err != nil {
		_ = ln.Close()
		return err
	}
	mux := http.NewServeMux()
	d := newTunnelDeps(s, reg, logger)
	d.Apps = newTunnelApps(s, bearer)
	h := tunnel.New(d, hub)
	h.Mount(mux)
	runCtx, stopRun := context.WithCancel(ctx)
	var run sync.WaitGroup
	run.Go(func() { _ = h.Run(runCtx) })
	defer run.Wait()
	defer stopRun()
	var protos http.Protocols
	protos.SetHTTP2(true)
	srv := &http.Server{Handler: s.hold.tunnel(mux), TLSConfig: tlsCfg, Protocols: &protos, ReadHeaderTimeout: 10 * time.Second, HTTP2: tunnelHTTP2(),
		ErrorLog: logging.HTTP(logger, nil)}
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err = httpserver.Shutdown(sctx, srv)
	if serr := <-errc; !errors.Is(serr, http.ErrServerClosed) && err == nil {
		err = serr
	}
	return err
}

// listenNotify runs the process's only pgnotify.Listen until ctx ends: org
// changes, command decisions, stream openings, terminations and MFA confirmations go to hub, GeoIP changes reload the database,
// license changes call licenseChanged (it must not block), AS key changes
// reload the keys (keysReload), plan changes clear plans (orgPlanChanged), a changed state of an organization what is kept of it in orgKeys
// (orgStateChanged), module subscriptions (subs, sealed here) run
// after the core handler of their channel. A reconnect may have lost
// notifications, so it clears every plan and organization key before the hub rebuilds its snapshots
// and refreshes the rest (see onReconnect). When the source of plans answers
// again for an organization after a failure, the hub rebuilds its snapshots: they
// may carry the grants of an old plan or of none. While the
// connection is down the hub caches no instance checks (ListenLost). The keys go
// when it drops too: after a failover the new primary may lack a key stored last,
// and this replica would go on sealing with it. A primary that vanishes without
// closing the connection is noticed only after about 25 s (db.Open); until then it does
// (docs/organization-data.md). The channel
// closes after Listen and the reloaders (with a reload in flight) ended.
func listenNotify(ctx context.Context, pool *pgxpool.Pool, hub *tunnel.Hub, plans *limits.Plans, reload func(context.Context) error, licenseChanged func(),
	keysReload func(context.Context) error, orgKeys orgMemory, subs *subscriptions, logger *slog.Logger) <-chan struct{} {
	geoip, geoipDone := reloader(ctx, "geoip", reload, logger)
	keys, keysDone := reloader(ctx, "oauth keys", keysReload, logger)
	license := func(string) { licenseChanged() }
	resync := func() { orgKeys.ForgetAll(); plans.InvalidateAll(); hub.Resync() }
	lost := func() { orgKeys.ForgetAll(); hub.ListenLost() }
	plans.OnRecovery(func(orgID uuid.UUID) { hub.OrgChanged(orgID.String()) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		core := map[string]func(string){pgnotify.OrgChanged: hub.OrgChanged, pgnotify.GeoIPChanged: geoip, pgnotify.ApprovalDecided: hub.ApprovalDecided,
			pgnotify.StreamOpen: hub.StreamOpen, pgnotify.SessionTerminate: hub.SessionTerminate,
			pgnotify.MFAConfirmed: hub.MFAConfirmed, pgnotify.LicenseChanged: license, pgnotify.OAuthKeyChanged: keys,
			pgnotify.OrgPlanChanged: orgPlanChanged(plans, hub.OrgChanged, logger), pgnotify.OrgStateChanged: orgStateChanged(orgKeys, logger)}
		_ = pgnotify.Listen(ctx, pool, subs.handlers(ctx, core, logger), onReconnect(resync, geoip, license, keys), lost)
		<-geoipDone
		<-keysDone
	}()
	return done
}

// onReconnect resyncs the hub and reloads GeoIP, the license and the AS keys
// after every LISTEN, the first included: a NOTIFY sent between newServices
// and the first LISTEN would be lost, and a reload of an unchanged month reads
// no blob. pgnotify calls it from one goroutine.
func onReconnect(resync func(), geoip, license, keys func(string)) func() {
	return func() {
		resync()
		geoip("")
		license("")
		keys("")
	}
}

// orgMemory is what this replica keeps of organizations until their state changes.
type orgMemory interface {
	Forget(orgID uuid.UUID)
	ForgetAll()
}

// orgReplica are the data keys and the clients of own buckets, which have the secret
// of the bucket. All of them go with the keys only: a client is checked at each use.
type orgReplica struct {
	*orgkey.Keys
	stores *orglife.Stores
}

func (s orgReplica) Forget(orgID uuid.UUID) {
	s.Keys.Forget(orgID)
	s.stores.Forget(orgID)
}

// orgStateChanged handles werbot_org_state_changed: it forgets the cached key
// of the organization in the payload, whose stored key may be gone. Any session
// can NOTIFY: other payloads are logged and dropped.
func orgStateChanged(keys orgMemory, logger *slog.Logger) func(payload string) {
	return func(payload string) {
		org, err := uuid.Parse(payload)
		if err != nil || org == uuid.Nil {
			logger.Warn("ignoring org_state_changed payload", "payload", payload)
			return
		}
		keys.Forget(org)
	}
}

// reloader returns a trigger that never blocks: one goroutine runs reload,
// one at a time, and a trigger during a reload runs one more; a failure is
// logged under name. done closes when that goroutine exits, after ctx ended
// and a running reload returned.
func reloader(ctx context.Context, name string, reload func(context.Context) error, logger *slog.Logger) (trigger func(string), done <-chan struct{}) {
	kick := make(chan struct{}, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		for {
			select {
			case <-ctx.Done():
				return
			case <-kick:
				if err := reload(ctx); err != nil && ctx.Err() == nil {
					logger.Warn(name+" reload failed", "err", err)
				}
			}
		}
	}()
	return func(string) {
		select {
		case kick <- struct{}{}:
		default:
		}
	}, exited
}
