// Package tunnel serves gateway.v1.TunnelService: the mTLS control plane that
// gateway instances use to fetch policy snapshots and open sessions. It never
// imports domains; the composition root adapts them to the interfaces below.
package tunnel

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/tlsca"
)

// Tunnel timings and limits.
const (
	SnapshotDebounce   = 500 * time.Millisecond
	StreamMaxAge       = 30 * time.Minute
	StreamMaxAgeJitter = 0.2
	HeartbeatTimeout   = 45 * time.Second
	CompressMinBytes   = 1024
)

// Gateway is the authenticated caller: ID is the pool, InstanceID the process.
// CertSerial is the instance's current certificate serial.
type Gateway struct {
	ID, InstanceID, OrgID uuid.UUID
	CertSerial            string
}

// User is an organization member resolved for an SSH login.
type User struct {
	ID      uuid.UUID
	Login   string
	TeamIDs []uuid.UUID
	Agent   *AgentRef // set for an agent certificate or an agent run's ticket; the user is its sponsor
}

// ResourceHealth is one probe result of a resource.
type ResourceHealth struct {
	ResourceID uuid.UUID
	OK         bool
	Error      string
	CheckedAt  time.Time
	// AgentReadonlyStatus is a check of the agent_readonly credential
	// (empty: none) of check version AgentReadonlyVersion, with its findings;
	// it ended at AgentReadonlyCheckedAt.
	AgentReadonlyStatus, AgentReadonlyDetail string
	AgentReadonlyVersion                     int64
	AgentReadonlyCheckedAt                   time.Time
	// Warnings and Version are of the last resource check, as the gateway sent
	// them: not bounded here.
	Warnings []string
	Version  string
}

// Handler implements gatewayv1connect.TunnelServiceHandler.
type Handler struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
	d       Deps
	hub     *Hub
	log     *slog.Logger
	streams *metrics.Gauge
	pushes  *metrics.Counter
	cuts    *metrics.Counter // builds that ran into refreshTimeout
	gz      gzipCache        // Connect messages, gzipped once for all streams

	reads     *reads    // the places of the reads before a session
	newBuilds newBuilds // snapshot builds shared by new streams
}

// New wires the handler and attaches hub to its snapshot builder and re-authentication.
func New(d Deps, hub *Hub) *Handler {
	if d.Metrics == nil {
		d.Metrics = metrics.NewRegistry()
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Reads == nil {
		d.Reads = dbx.ReadPlaces(nil)
	}
	h := &Handler{d: d, hub: hub, log: d.Logger, reads: newReads(d.Reads),
		streams: d.Metrics.Gauge("werbot_tunnel_streams", "Open gateway tunnel streams on this replica."),
		pushes:  d.Metrics.Counter("werbot_snapshot_pushes_total", "Policy snapshots sent to gateways."),
		cuts:    d.Metrics.Counter("werbot_snapshot_builds_cut_total", "Policy snapshot builds cut at their time limit.")}
	hub.attach(h)
	return h
}

// Mount registers TunnelService behind the mTLS middleware. Connect has its
// own handler: its gzip compressor encodes each distinct message once for
// all streams (gzipCache); the other procedures keep the default one. Stream
// has its own read limit (mountStream).
func (h *Handler) Mount(mux *http.ServeMux) {
	opts := connect.WithHandlerOptions(connect.WithCompressMinBytes(CompressMinBytes),
		connect.WithReadMaxBytes(readMaxBytes), connect.WithInterceptors(validate.NewInterceptor()))
	path, handler := gatewayv1connect.NewTunnelServiceHandler(h, opts)
	mux.Handle(path, h.mtls(handler))
	stream := connect.NewBidiStreamHandler(gatewayv1connect.TunnelServiceConnectProcedure, h.Connect, opts,
		connect.WithSchema(gatewayv1.File_gateway_v1_tunnel_proto.Services().ByName("TunnelService").Methods().ByName("Connect")),
		connect.WithCompression("gzip", func() connect.Decompressor { return &gzip.Reader{} },
			func() connect.Compressor { return &gzipOnce{c: &h.gz} }))
	mux.Handle(gatewayv1connect.TunnelServiceConnectProcedure, h.mtls(stream))
	h.mountStream(mux)
}

// readMaxBytes caps one tunnel message; a snapshot only travels server → gateway.
// The worst valid heartbeat (console denials at their bounds) fits it while a
// gateway keeps the warnings and version of each probe result, which no rule
// bounds, within 600 bytes.
const readMaxBytes = 4 << 20

type ctxKey int

const (
	gatewayKey ctxKey = iota
	serialKey
)

func withGateway(ctx context.Context, g Gateway) context.Context {
	return context.WithValue(ctx, gatewayKey, g)
}

func gatewayFrom(ctx context.Context) (Gateway, bool) {
	g, ok := ctx.Value(gatewayKey).(Gateway)
	return g, ok
}

// mtls authenticates the verified client certificate on every request: the
// CN names the pool and instance, the serial must match the enrolled one. A
// check is answered from the hub's cache until a change notification drops it.
func (h *Handler) mtls(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			http.Error(w, "verified client certificate required", http.StatusUnauthorized)
			return
		}
		cert := r.TLS.VerifiedChains[0][0]
		gatewayID, instanceID, err := tlsca.ParseGatewayCN(cert.Subject.CommonName)
		if err != nil {
			http.Error(w, "unknown gateway", http.StatusUnauthorized)
			return
		}
		serial := cert.SerialNumber.Text(16)
		g, gen, ok := h.hub.auth.get(gatewayID, instanceID, serial)
		if !ok {
			if g, err = h.d.Gateways.Authenticate(r.Context(), gatewayID, instanceID, serial); err != nil {
				h.log.Warn("tunnel: gateway rejected", "gateway_id", gatewayID, "instance_id", instanceID, "error", err)
				switch {
				case errors.Is(err, ErrNoInstance): // with words that no proxy uses: the gateway ends its sessions
					_ = connect.NewErrorWriter().Write(w, r, authError(err))
				case revoked(err):
					http.Error(w, "unknown gateway", http.StatusUnauthorized)
				default:
					http.Error(w, "try again later", http.StatusServiceUnavailable)
				}
				return
			}
			h.hub.auth.put(gen, serial, g)
		}
		ctx := context.WithValue(withGateway(r.Context(), g), serialKey, serial)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// revoked reports whether an Authenticate or Heartbeat error means the
// instance is gone (Unauthenticated) rather than a retryable failure (Unavailable).
func revoked(err error) bool {
	return errors.Is(err, apperr.ErrUnauthenticated) || errors.Is(err, apperr.ErrNotFound)
}

// ErrNoInstance is what Gateways.Authenticate returns when the database was read and has
// no such instance.
var ErrNoInstance = fmt.Errorf("gateway instance does not exist: %w", apperr.ErrUnauthenticated)

// authError is the stream error for a failed re-authentication. The gateway knows the
// text of ErrNoInstance (noInstance in internal/gateway).
func authError(err error) error {
	if errors.Is(err, ErrNoInstance) {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("gateway instance does not exist"))
	}
	if revoked(err) {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("gateway is not authenticated"))
	}
	return unavailable("gateway authentication unavailable")
}

// caller returns the authenticated gateway; every handler takes org, pool and
// instance from here, never from the request.
func caller(ctx context.Context) (Gateway, error) {
	g, ok := gatewayFrom(ctx)
	if !ok {
		return Gateway{}, connect.NewError(connect.CodeUnauthenticated, apperr.ErrUnauthenticated)
	}
	return g, nil
}
