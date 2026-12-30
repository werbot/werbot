package app

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// unusedWait is more than http.Server.Shutdown waits for a connection that was
// opened and never used (up to 6s from its opening) and less than two such
// waits.
const unusedWait = 8 * time.Second

// stoppable starts serve with every server on pool and returns its config and
// startServe's stop.
func stoppable(t *testing.T, pool *pgxpool.Pool) (config.Config, func()) {
	t.Helper()
	httpAddr := freeAddr(t)
	cfg := config.Config{HTTPAddr: httpAddr, PublicURL: "http://" + httpAddr, MetricsAddr: freeAddr(t), WebEmbedded: true}
	withTestDefaults(t, &cfg)
	return cfg, startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
}

// h2Preface is what an HTTP/2 client sends first: the preface and empty SETTINGS.
const h2Preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00"

// unused opens a connection to addr that sends nothing and waits until the
// server accepted it: the close of a listener resets one it did not accept. The
// request on a second connection shows that, since a server accepts in order; a
// TLS server answers it too, with 400.
func unused(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	next := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}} // a connection of its own
	res, err := next.Get("http://" + addr + "/healthz")
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	return c
}

// stopping runs stop in the background; the channel gets how long it took,
// also when stop gave up and failed the test.
func stopping(stop func()) <-chan time.Duration {
	took := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		defer func() { took <- time.Since(start) }()
		stop()
	}()
	return took
}

// refuses waits until the server at addr no longer accepts connections.
func refuses(t *testing.T, addr string) {
	t.Helper()
	require.Eventually(t, func() bool {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			_ = c.Close()
		}
		return err != nil
	}, 2*time.Second, 20*time.Millisecond, "%s still accepts connections", addr)
}

func TestServeStopUnusedConnections(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg, stop := stoppable(t, pool)
	for _, addr := range []string{cfg.HTTPAddr, cfg.MetricsAddr, cfg.GatewayAddr, cfg.InternalAddr} {
		unused(t, addr)
	}
	assert.Less(t, <-stopping(stop), unusedWait)
}

// A server that waits for a connection holds back no other one: each of them
// stops accepting at once, so no later connection adds its own wait.
func TestServeStopsServersTogether(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg, stop := stoppable(t, pool)
	opened := time.Now()
	unused(t, cfg.HTTPAddr)
	took := stopping(stop)
	for _, addr := range []string{cfg.HTTPAddr, cfg.MetricsAddr, cfg.GatewayAddr, cfg.InternalAddr} {
		refuses(t, addr)
	}
	assert.Less(t, <-took, unusedWait)
	assert.Greater(t, time.Since(opened), 4*time.Second, "control: the stop waited for the connection of the HTTP server")
}

// A gateway that finishes its handshake just after the tunnel began to shut
// down does not hold the stop until its limit.
func TestServeStopLateTunnelHandshake(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg, stop := stoppable(t, pool)
	ca := testServeOpts(t, cfg, pool).CA
	key, csr := newCSR(t)
	cert, err := ca.IssueClient(csr, uuid.NewString(), time.Hour)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca.RootPEM()))

	c := unused(t, cfg.GatewayAddr)
	took := stopping(stop)
	refuses(t, cfg.GatewayAddr)
	tc := tls.Client(c, &tls.Config{RootCAs: roots, ServerName: "localhost", Certificates: []tls.Certificate{withCert(t, key, cert)},
		NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13})
	_, err = io.WriteString(tc, h2Preface)
	require.NoError(t, err)
	assert.Less(t, <-took, 5*time.Second)
}

// The same on the main HTTP server, which speaks HTTP/2 without TLS.
func TestServeStopLateHTTP2(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg, stop := stoppable(t, pool)
	c := unused(t, cfg.HTTPAddr)
	took := stopping(stop)
	refuses(t, cfg.HTTPAddr)
	_, err := io.WriteString(c, h2Preface)
	require.NoError(t, err)
	assert.Less(t, <-took, 5*time.Second)
}

// A session of the embedded gateway that ends while the server stops is
// recorded with its own end: the tunnel still serves the draining gateway.
func TestServeStopEmbeddedSessionEnds(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	var alice, srv uuid.UUID
	drained := make(chan struct{})
	target := sshtest.StartTarget(t, "target-secret", nil)
	t.Run("server", func(t *testing.T) { // its cleanup stops the server
		s := embeddedStack(t, pool, dbURL, true)
		alice = uuid.MustParse(s.alice)
		host, port := hostPort(t, target.Addr)
		srv = s.createResource(t, uuid.MustParse(localPool(t, s.api.gws, 1, 15*time.Second).GetId()), "srv", "ssh",
			&sshv1.Config{Host: host, Port: port, Login: "root"}, target.Password, true)
		s.resourceReady(t, "srv")
		c, _, err := s.dial(s.gwSSH, "alice+srv", s.key)
		require.NoError(t, err)
		t.Cleanup(func() { // runs before the stop, which waits for the session
			go func() {
				defer c.Close() //nolint:errcheck // test client
				for range time.Tick(20 * time.Millisecond) {
					res, err := http.Get(s.url + "/readyz")
					if err != nil {
						return
					}
					_ = res.Body.Close()
					if res.StatusCode == http.StatusServiceUnavailable {
						close(drained)
						return
					}
				}
			}()
		})
		shellOn(t, c)
	})
	select {
	case <-drained:
	default:
		t.Fatal("the server stopped without draining")
	}
	_, reason := sessionEnd(t, pool, alice, srv)
	assert.Equal(t, "closed", reason)
}
