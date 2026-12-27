package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/tunnel"
)

// newServers are the main HTTP server on cfg.HTTPAddr with handler and, when
// cfg.MetricsAddr is set, the metrics server.
func newServers(cfg config.Config, handler http.Handler, reg *metrics.Registry) []*http.Server {
	servers := []*http.Server{httpserver.New(cfg.HTTPAddr, handler)}
	if cfg.MetricsAddr != "" {
		mmux := http.NewServeMux()
		mmux.Handle("/metrics", reg.Handler())
		servers = append(servers, httpserver.New(cfg.MetricsAddr, mmux))
	}
	return servers
}

// listeners are serve's, all bound before /readyz answers: the HTTP
// servers', the gateway tunnel's, the relay's and, with --with-gateway, the
// embedded gateway's SSH listener (nil without).
type listeners struct {
	http                []net.Listener
	gateway, relay, ssh net.Listener
}

// listen binds the listeners of servers, the gateway tunnel, the relay and,
// with o.WithGateway, the embedded gateway; on an error it closes those it
// bound.
func listen(servers []*http.Server, cfg config.Config, s *services, o serveOpts) (listeners, error) {
	lns, err := httpserver.Listen(servers)
	if err != nil {
		return listeners{}, err
	}
	gln, err := net.Listen("tcp", cfg.GatewayAddr)
	if err != nil {
		closeAll(lns)
		return listeners{}, err
	}
	rln, err := s.Relay.Listen()
	if err != nil {
		closeAll(append(lns, gln))
		return listeners{}, fmt.Errorf("relay: %w", err)
	}
	l := listeners{http: lns, gateway: gln, relay: rln}
	if o.WithGateway {
		if l.ssh, err = listenEmbeddedSSH(o.Getenv); err != nil {
			closeAll(append(lns, gln, rln))
			return listeners{}, err
		}
	}
	return l, nil
}

// closeSSH closes the embedded gateway's SSH listener, if any.
func (l listeners) closeSSH() {
	if l.ssh != nil {
		_ = l.ssh.Close()
	}
}

// running is what serve started: the HTTP servers and their errors (errc,
// the relay's too), the gateway tunnel (plane), the relay, the NOTIFY
// listener, the license reloader, the look for secrets to reseal and the
// embedded gateway, and which of them already stopped.
type running struct {
	servers                                    []*http.Server
	errc, plane, embedded                      chan error
	relayDone, listening, licensing, resealing <-chan struct{}
	hold                                       *hold
	hub                                        *tunnel.Hub
	planeDone, embeddedDone                    bool
}

// startReseal looks for secrets that still have the installation key until ctx
// ends; the orglife.reseal jobs move them. Nothing waits for it: every reader
// takes both kinds of keys.
func startReseal(ctx context.Context, s *services) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		orglife.KeepResealed(ctx, s.pool, s.Jobs, s.Box.KeyID(), s.Logger)
	}()
	return done
}

// wait blocks until a server, the gateway tunnel or the embedded gateway
// stops, the start of a held server fails or ctx ends; it returns the error that ends serve.
func (r *running) wait(ctx context.Context) (err error) {
	select {
	case err = <-r.errc:
	case err = <-r.hold.failure():
	case err = <-r.plane:
		r.planeDone = true
	case err = <-r.embedded:
		r.embeddedDone = true
		if err == nil && ctx.Err() == nil {
			err = errors.New("embedded gateway stopped")
		}
	case <-ctx.Done():
	}
	return err
}

// stop shuts down what serve started, once /readyz drains and the embedded
// gateway's context ended: it lets the embedded gateway drain its sessions
// (it still needs the tunnel), closes the tunnel streams, ends pctx (the
// gateway tunnel starts to shut down), waits for the relay (its browser streams
// close and its replica row goes), shuts the HTTP servers down, all at once,
// waits for the gateway tunnel, the NOTIFY listener, the license reloader and
// the look for secrets to reseal, and stops River, each within 10s.
func (r *running) stop(ctx context.Context, pcancel context.CancelFunc, s *services, gatewayAddr string, logger *slog.Logger) {
	if !r.embeddedDone {
		if gerr := <-r.embedded; gerr != nil {
			logger.Error("embedded gateway shutdown", "error", gerr)
		}
	}
	r.hub.Shutdown()
	pcancel()
	<-r.relayDone // its WebSockets closed and its row removed
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var servers sync.WaitGroup
	for _, srv := range r.servers {
		servers.Go(func() {
			if serr := httpserver.Shutdown(sctx, srv); serr != nil {
				logger.Error("server shutdown", "addr", srv.Addr, "error", serr)
			}
		})
	}
	servers.Wait()
	if !r.planeDone {
		if perr := <-r.plane; perr != nil {
			logger.Error("gateway tunnel shutdown", "addr", gatewayAddr, "error", perr)
		}
	}
	<-r.listening
	<-r.licensing
	<-r.resealing
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer rcancel()
	r.hold.settle(rctx) // River never starts after it stopped
	if rerr := s.Jobs.Stop(rctx); rerr != nil {
		logger.Error("river stop", "error", rerr)
	}
}
