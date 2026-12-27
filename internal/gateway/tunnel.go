package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// renewRetry is the pause after a failed certificate renewal.
const renewRetry = time.Minute

// errRenewed cancels the stream that still runs on the replaced certificate.
var errRenewed = errors.New("client certificate renewed")

// ErrCertExpired ends Run: an expired client certificate opens no stream and cannot be
// renewed, so the instance has to enroll again.
var ErrCertExpired = errors.New("gateway certificate expired; the instance must enroll again")

// tunnelConn is one transport with its client; renewal swaps both.
type tunnelConn struct {
	tr  *http.Transport
	rpc gatewayv1connect.TunnelServiceClient
}

// tunnelClient keeps the Connect stream to the control plane and makes its unary calls.
type tunnelClient struct {
	heartbeatEvery, backoffMin, backoffMax, callTimeout time.Duration
	reconnectGrace                                      time.Duration // readiness kept across a planned reconnect
	removedAfter                                        time.Duration // how long the server has to say that the instance does not exist before onRemoved

	st        state
	roots     *x509.CertPool
	certs     *certStore
	log       *slog.Logger
	gauge     *metrics.Gauge
	conn      atomic.Pointer[tunnelConn]
	policy    atomic.Pointer[Policy]
	pool      atomic.Pointer[[]uuid.UUID] // online instances of the pool; nil until the server sent them
	changed   chan struct{}               // capacity 1: a new Policy was stored
	connected atomic.Bool
	announced bool                      // "tunnel: connected" was logged for this stream; stream goroutine only
	graceEnd  atomic.Int64              // unix nanoseconds: Connected stays true until then after a planned close
	downAt    atomic.Pointer[time.Time] // connected last became false; the start time before that
	held      atomic.Bool               // the server refused the last stream for its installation (Held)
	approvals approvals                 // the waits for approval decisions
	mfaWaits  approvals                 // the waits for MFA confirmations, by challenge id
	// the stream's commands, set before Run; they run on the stream goroutine and
	// must not block. nil: the command is ignored
	onOpenStream func(streamOpen)
	onTerminate  func(sessionID uuid.UUID)
	onSnapshot   func(s *gatewayv1.Snapshot) // a snapshot that compiled, before its Policy is stored
	onModules    func(s *gatewayv1.Snapshot) // the same snapshot once its Policy is stored: the module callbacks
	onRemoved    func()                      // the server has said for removedAfter that the instance does not exist

	mu           sync.Mutex
	cancelStream context.CancelCauseFunc // the current stream
}

func newTunnelClient(st state, roots *x509.CertPool, certs *certStore, reg *metrics.Registry, logger *slog.Logger) *tunnelClient {
	c := &tunnelClient{
		heartbeatEvery: 15 * time.Second, backoffMin: time.Second, backoffMax: 30 * time.Second, callTimeout: 10 * time.Second,
		reconnectGrace: 5 * time.Second, removedAfter: time.Minute,
		st: st, roots: roots, certs: certs, log: logger, changed: make(chan struct{}, 1),
		gauge: reg.Gauge("werbot_gateway_tunnel_connected", "1 while the tunnel stream is open and its latest snapshot compiled."),
	}
	now := time.Now()
	c.downAt.Store(&now)
	c.dial()
	return c
}

// tunnelStreamBuffer is what a stream of the tunnel holds at most when the gateway does not
// read it. Go's default is 4 MiB. The connection has no bound of its own, or one stream that
// waits would hold back the others.
const tunnelStreamBuffer = 1 << 20

// newTransport is the HTTP/2-only mTLS transport of the tunnel: TLS 1.3, the pinned CA
// only, the live client certificate and HTTP/2 pings that detect a dead connection.
func newTransport(roots *x509.CertPool, certs *certStore, serverName string) *http.Transport {
	var protos http.Protocols
	protos.SetHTTP2(true)
	return &http.Transport{
		Protocols: &protos,
		TLSClientConfig: &tls.Config{
			MinVersion:           tls.VersionTLS13,
			RootCAs:              roots,
			ServerName:           serverName,
			NextProtos:           []string{"h2"},
			GetClientCertificate: certs.GetClientCertificate,
		},
		HTTP2:           &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second, MaxReceiveBufferPerStream: tunnelStreamBuffer},
		IdleConnTimeout: 90 * time.Second, // closes the connection left behind by a renewal
	}
}

// dial swaps in a fresh transport, so the next connection presents the current certificate.
func (c *tunnelClient) dial() {
	host := "" // an invalid URL fails every call
	if u, err := url.Parse(c.st.TunnelURL); err == nil {
		host = u.Hostname()
	}
	tr := newTransport(c.roots, c.certs, host)
	old := c.conn.Swap(&tunnelConn{tr: tr, rpc: gatewayv1connect.NewTunnelServiceClient(&http.Client{Transport: tr}, c.st.TunnelURL)})
	if old != nil {
		old.tr.CloseIdleConnections()
	}
}

// Policy is the latest snapshot; nil until the first one arrives.
func (c *tunnelClient) Policy() *Policy { return c.policy.Load() }

// PolicyChanged receives after a new Policy is stored; signals in between coalesce.
func (c *tunnelClient) PolicyChanged() <-chan struct{} { return c.changed }

// Connected reports whether the stream is open and its latest snapshot compiled. After a
// planned close it stays true while the reconnect runs, for at most reconnectGrace.
func (c *tunnelClient) Connected() bool {
	return c.connected.Load() || time.Now().UnixNano() < c.graceEnd.Load()
}

// DisconnectedSince is zero while Connected; otherwise when the stream or its
// compiled snapshot was last lost (the start time before the first one). The grace
// of a planned reconnect delays it from being reported, not the time it reports.
func (c *tunnelClient) DisconnectedSince() time.Time {
	if c.Connected() {
		return time.Time{}
	}
	return *c.downAt.Load()
}

// setConnected runs on the stream goroutine only.
func (c *tunnelClient) setConnected(v bool) {
	if !v && c.connected.Load() { // stored before the flag drops: DisconnectedSince never reads an older loss
		now := time.Now()
		c.downAt.Store(&now)
	}
	c.connected.Store(v)
	if !v {
		c.gauge.Set(0)
		return
	}
	c.gauge.Set(1)
	if !c.announced { // deploy/install.sh waits for this line
		c.announced = true
		c.log.Info("tunnel: connected")
	}
}

// Run keeps the stream open and the certificate fresh until ctx ends, then returns nil.
// A broken stream leaves active sessions and the last snapshot alone, unless the server
// has said for removedAfter that the instance does not exist (onRemoved). Once the client
// certificate has expired, the next stream end returns ErrCertExpired. A
// heartbeat whose send fails goes to undelivered.
func (c *tunnelClient) Run(ctx context.Context, heartbeat func() *gatewayv1.Heartbeat, undelivered func(*gatewayv1.Heartbeat)) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { c.renewLoop(ctx) })
	defer wg.Wait()
	defer cancel() // before wg.Wait: renewLoop exits
	defer func() { c.conn.Load().tr.CloseIdleConnections() }()
	failures := 0
	var removed removedSince
	for {
		got, err := c.stream(ctx, heartbeat, undelivered)
		if ctx.Err() != nil {
			return nil
		}
		c.held.Store(isHeld(err))
		if removed.ended(err, got, time.Now(), c.removedAfter) && c.onRemoved != nil {
			c.onRemoved()
		}
		if exp := c.certs.Leaf().NotAfter; !time.Now().Before(exp) {
			c.log.ErrorContext(ctx, "tunnel: client certificate expired", "expired_at", exp, "error", err)
			return ErrCertExpired
		}
		if got {
			failures = 0
		}
		if retryNow(err, got) {
			c.log.InfoContext(ctx, "tunnel: reconnecting", "reason", err)
			continue
		}
		c.graceEnd.Store(0) // unplanned break or failed reconnect: not ready at once
		d := backoff(failures, c.backoffMin, c.longestPause())
		failures++
		lvl := slog.LevelWarn
		if connect.CodeOf(err) == connect.CodeUnauthenticated { // revoked instance or unknown serial
			lvl = slog.LevelError
		}
		c.log.Log(ctx, lvl, "tunnel: stream failed", "error", err, "retry_in", d)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(d):
		}
	}
}

// renewLoop renews the certificate at 2/3 of its lifetime; a failure retries after renewRetry.
func (c *tunnelClient) renewLoop(ctx context.Context) {
	t := time.NewTimer(time.Until(renewAt(c.certs.Leaf())))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		next := renewRetry
		if err := c.renew(ctx); err != nil {
			c.log.ErrorContext(ctx, "tunnel: certificate renewal failed", "error", err, "retry_in", next)
		} else {
			next = time.Until(renewAt(c.certs.Leaf()))
		}
		t.Reset(next)
	}
}

// renew gets a certificate for a new key, stores the pair and reconnects with it.
// The key rotates, so the crash window of certStore.Replace applies: a crash between
// its two renames leaves an unloadable pair and the instance must re-enroll.
func (c *tunnelClient) renew(ctx context.Context) error {
	keyPEM, csr, err := newCSR()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.RenewCertificate(ctx, connect.NewRequest(&gatewayv1.RenewCertificateRequest{CsrDer: csr}))
	if err != nil {
		return fmt.Errorf("renew certificate: %w", err)
	}
	if err := verifyClientCert(resp.Msg.GetCertPem(), c.roots); err != nil {
		return fmt.Errorf("renew certificate: %w", err)
	}
	if err := c.certs.Replace(resp.Msg.GetCertPem(), keyPEM); err != nil {
		return err
	}
	c.dial()
	c.mu.Lock()
	if c.cancelStream != nil {
		c.cancelStream(errRenewed)
	}
	c.mu.Unlock()
	return nil
}
