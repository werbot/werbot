package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/gateway/wsfront"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// Serve runs the gateway with the SSH front on ln and no HTTP endpoint.
func Serve(ctx context.Context, cfg Config, ln net.Listener, logger *slog.Logger) error {
	return serve(ctx, cfg, ln, nil, nil, nil, logger)
}

// Run listens on cfg.SSHAddr (unless cfg.SSHListener is set) and, when set, cfg.HTTPAddr,
// cfg.WSAddr and cfg.HTTPSAddr, then serves until ctx ends. It closes every listener when
// it returns.
func Run(ctx context.Context, cfg Config, logger *slog.Logger) error {
	var err error
	sshLn := cfg.SSHListener
	if sshLn == nil {
		if sshLn, err = net.Listen("tcp", cfg.SSHAddr); err != nil {
			return fmt.Errorf("gateway ssh listen: %w", err)
		}
	}
	var httpLn net.Listener
	if cfg.HTTPAddr != "" {
		if httpLn, err = net.Listen("tcp", cfg.HTTPAddr); err != nil {
			_ = sshLn.Close()
			return fmt.Errorf("gateway http listen: %w", err)
		}
	}
	wsLn, err := listenWS(cfg)
	if err != nil {
		closeAll(sshLn, httpLn)
		return err
	}
	httpsLn, err := listenHTTPS(cfg)
	if err != nil {
		closeAll(sshLn, httpLn, wsLn)
		return err
	}
	return serve(ctx, cfg, sshLn, httpLn, wsLn, httpsLn, logger)
}

// newWSListener opens the WebSocket input; tests count its calls.
var newWSListener = wsfront.Listener

// listenWS opens the WebSocket input of cfg, or none (nil) when cfg.WSAddr is
// empty. A bind error keeps its *net.OpError.
func listenWS(cfg Config) (net.Listener, error) {
	if cfg.WSAddr == "" {
		return nil, nil
	}
	ln, err := newWSListener(cfg.WSAddr, cfg.WSTLSCert, cfg.WSTLSKey, cfg.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("gateway ws listen: %w", err)
	}
	return ln, nil
}

// serve enrolls (or loads the identity), keeps the tunnel and serves SSH on sshLn
// and wsLn (nil: off; never behind the PROXY protocol), web applications on httpsLn
// (nil: off) and on the streams the server relays, /readyz, /metrics on httpLn (nil:
// off) until ctx ends, a listener fails or the tunnel stops for good (expired
// certificate). Session ends and recordings go through the spool in DataDir/spool. On
// stop it drains: new sessions are refused at once, running ones get
// cfg.DrainTimeout, and writing the rest to the spool and delivering the ends get up
// to 20s together; what is left stays on disk for the next start. The tunnel error, if
// any, is returned after the drain.
func serve(ctx context.Context, cfg Config, sshLn, httpLn, wsLn, httpsLn net.Listener, logger *slog.Logger) error {
	defer closeAll(sshLn, httpLn, wsLn, httpsLn) // closed twice on the normal path
	if cfg.Metrics == nil {
		cfg.Metrics = metrics.NewRegistry() // shared by the pipeline and the tunnel
	}
	st, certs, roots, err := ensureEnrolled(ctx, cfg, &http.Client{Timeout: 30 * time.Second}, connectors())
	if err != nil {
		return err
	}
	hostKey, err := loadHostKey(cfg.DataDir)
	if err != nil {
		return err
	}
	tc := newTunnelClient(st, roots, certs, cfg.Metrics, logger)
	cfg.Runtime.bind(tc)
	// Gauge, not GaugeFunc: the embedded gateway runs serve again on the same registry
	gauge := cfg.Metrics.Gauge("werbot_gateway_spool_bytes", "Unsent recording bytes in the gateway spool.")
	sp, err := recorder.OpenSpool(filepath.Join(cfg.DataDir, "spool"), tc, recorder.SpoolOptions{Gauge: gauge, Metrics: cfg.Metrics}, logger)
	if err != nil {
		return err
	}
	var p *Pipeline
	if cfg.Recording == nil { // tests bring their own
		cfg.Recording = func(id uuid.UUID, cols, rows int, format string) RecordingSink { // called by Pipeline.Open, after p is set
			return recorder.New(id, cols, rows, sp, recorder.Options{Terminate: p.active.Terminate, Logger: logger, Format: format})
		}
	}
	p = newPipeline(tc, cfg, logger)
	p.spool = sp
	cfg.Runtime.bindReports(sp, p.cfg.SpoolMax)
	cfg.Runtime.bindPipeline(p)
	tc.onTerminate = func(id uuid.UUID) { p.active.Terminate(id, "terminated") } // a gateway cut: no exit status
	tc.onSnapshot, tc.onModules, tc.onRemoved = p.snapshotApplied, p.modulesApplied, p.instanceRemoved
	relayLn := startWebFront(tc, p, logger)
	spoolCtx, stopSpool := context.WithCancel(context.WithoutCancel(ctx))
	spoolDone := make(chan struct{})
	go func() {
		defer close(spoolDone)
		_ = sp.Run(spoolCtx) // nil once spoolCtx ends
	}()
	// the sweeper ends sessions and the prober checks targets until the drain is over,
	// then both stop before the spool closes
	sweepCtx, stopSweep := context.WithCancel(context.WithoutCancel(ctx))
	sweepDone, probeDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sweepDone)
		p.sweep(sweepCtx)
	}()
	go func() {
		defer close(probeDone)
		p.health.run(sweepCtx, st.InstanceID, tc.poolInstances)
	}()

	// the tunnel outlives ctx: the spool still sends EndSession through it after the drain
	tunnelCtx, stopTunnel := context.WithCancel(context.WithoutCancel(ctx))
	tunnelDone := make(chan struct{})
	var tunnelErr error // read after tunnelDone
	go func() {
		defer close(tunnelDone)
		tunnelErr = tc.Run(tunnelCtx, p.heartbeat, p.undelivered) // nil once tunnelCtx ends
	}()

	var hs *http.Server
	if httpLn != nil {
		hs = &http.Server{Handler: newHTTPHandler(p, cfg.Metrics), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := hs.Serve(httpLn); !errors.Is(err, http.ErrServerClosed) {
				logger.Error("gateway: http server failed", "error", err)
			}
		}()
	}

	// the front stops only after /readyz turned 503, so balancers see it first
	frontCtx, stopFront := context.WithCancel(context.WithoutCancel(ctx))
	defer stopFront()
	drained := make(chan struct{})
	var limit time.Time // of the delivery; read after drained
	go func() {
		select {
		case <-ctx.Done():
		case <-p.active.drained: // a failed listener drains too (serveFronts)
		case <-tunnelDone: // so does a tunnel that cannot reconnect
		}
		p.active.startDrain()
		stopFront()
		limit = p.drain(cfg.DrainTimeout)
		close(drained)
	}()
	logger.Info("gateway: serving", "ssh_addr", sshLn.Addr().String(), "instance_id", st.InstanceID)
	httpsDone := serveHTTPS(frontCtx, httpsLn, tc, p, logger)
	sweepWindow()
	err = serveFronts(frontCtx, newSSHFront(cfg, hostKey, logger), p, wrapListener(sshLn, cfg.ProxyProtocol), wsLn, relayLn)
	<-drained
	err = errors.Join(err, <-httpsDone) // its requests ended with their sessions
	stopSweep()
	<-sweepDone
	<-probeDone

	select {
	case <-tunnelDone: // the tunnel stopped for good: nothing gets through
	default:
		p.waitEnds(limit)
	}
	stopSpool()
	<-spoolDone
	if err := sp.Shutdown(); err != nil { // a session that ignored the drain cannot write into the next serve's spool
		logger.Warn("gateway: close spool", "error", err)
	}
	stopTunnel()
	<-tunnelDone
	if hs != nil {
		// Close, not Shutdown: the drain is over, and Shutdown waits up to 5s for a
		// probe connection that was opened but never sent a request (StateNew).
		_ = hs.Close()
	}
	return errors.Join(err, tunnelErr)
}

// serveFronts serves front on every non-nil listener of lns until ctx ends. The
// first listener to fail starts the drain (which ends ctx in serve); serveFronts
// waits for every listener and returns their errors.
func serveFronts(ctx context.Context, front *sshFront, p *Pipeline, lns ...net.Listener) error {
	errs := make(chan error, len(lns))
	n := 0
	for _, ln := range lns {
		if ln != nil {
			n++
			go func() { errs <- front.Serve(ctx, ln, p) }()
		}
	}
	var failed []error
	for range n {
		if err := <-errs; err != nil {
			p.active.startDrain()
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// closeAll closes every non-nil listener of lns.
func closeAll(lns ...net.Listener) {
	for _, ln := range lns {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

// waitEnds waits up to flushTimeout, but not after limit, for the spool to deliver every
// pending session end.
func (p *Pipeline) waitEnds(limit time.Time) {
	deadline := time.Now().Add(min(time.Until(limit), p.flushTimeout))
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for len(p.spool.PendingEnds()) > 0 && time.Now().Before(deadline) {
		<-tick.C
	}
}

// startWebFront serves the browser streams the server announces on tc until
// the pipeline stops: through the drain a new ticket is refused (ErrNotReady),
// running web sessions end like SSH ones. Its sessions end before the spool
// closes: the drain waits for them. The returned listener has the relayed SSH
// connections.
func startWebFront(tc *tunnelClient, p *Pipeline, logger *slog.Logger) net.Listener {
	wf := newWebFront(tc, logger)
	tc.onOpenStream = wf.enqueue
	go func() { _ = wf.Serve(p.stop, p) }()
	return wf.relay
}
