package app

// The gateway instances of the e2e stack: running one until it is up, and
// reading the identity it saved.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// countingListener counts the connections the gateway accepts.
type countingListener struct {
	net.Listener
	n *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

var tunnelUp = regexp.MustCompile(`(?m)^werbot_gateway_tunnel_connected 1$`)

// startGateway runs a gateway instance in a new DataDir enrolling with token
// and waits until its tunnel has a snapshot or Serve returned (its error).
func (s *stack) startGateway(t *testing.T, token string) (sshAddr, dataDir string, err error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	dataDir = t.TempDir()
	err = runUntilUp(t, func(ctx context.Context, reg *metrics.Registry) error {
		cfg := gateway.Config{ServerURL: s.url, JoinToken: token, DataDir: dataDir, Name: "gw-test",
			IdleTimeout: time.Minute, DrainTimeout: time.Second, MaxSessions: 100, Metrics: reg}
		return gateway.Serve(ctx, cfg, countingListener{ln, &s.accepted}, slog.New(slog.DiscardHandler))
	})
	if err != nil {
		return "", dataDir, err
	}
	return ln.Addr().String(), dataDir, nil
}

// runUntilUp runs the gateway instance of run (metrics in reg) until the test
// cleanup and waits until its tunnel has a snapshot or run returned (its error).
func runUntilUp(t *testing.T, run func(ctx context.Context, reg *metrics.Registry) error) error {
	t.Helper()
	reg := metrics.NewRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	var serveErr error
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		serveErr = run(ctx, reg)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(15 * time.Second):
			t.Error("gateway did not stop within 15s")
		}
	})
	require.Eventually(t, func() bool {
		select {
		case <-stopped:
			return true
		default:
		}
		rec := httptest.NewRecorder()
		reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return tunnelUp.MatchString(rec.Body.String())
	}, 15*time.Second, 20*time.Millisecond)
	select {
	case <-stopped:
		return serveErr
	default:
		return nil
	}
}

// instanceIdentity reads the gateway and instance ids an instance saved in dataDir.
func instanceIdentity(t *testing.T, dataDir string) (gatewayID, instanceID uuid.UUID, tunnelURL string) {
	t.Helper()
	var st struct {
		GatewayID  uuid.UUID `json:"gateway_id"`
		InstanceID uuid.UUID `json:"instance_id"`
		TunnelURL  string    `json:"tunnel_url"`
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "gateway.json")) //nolint:gosec // test temp dir
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &st))
	return st.GatewayID, st.InstanceID, st.TunnelURL
}

// readData reads a file of an instance's DataDir.
func readData(t *testing.T, dataDir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dataDir, name)) //nolint:gosec // test temp dir
	require.NoError(t, err)
	return b
}

// instanceClient is a tunnel client with the certificate of the instance in dataDir.
func instanceClient(t *testing.T, dataDir string) gatewayv1connect.TunnelServiceClient {
	t.Helper()
	cert, err := tls.X509KeyPair(readData(t, dataDir, "gateway.crt"), readData(t, dataDir, "gateway.key"))
	require.NoError(t, err)
	_, _, turl := instanceIdentity(t, dataDir)
	c, _ := tunnelClient(t, turl, readData(t, dataDir, "ca.crt"), cert)
	return c
}
