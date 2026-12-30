package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/tunnel"
)

// countedGateways knows every instance and counts how often it is asked.
type countedGateways struct {
	tunnel.Gateways
	n atomic.Int32
}

func (g *countedGateways) Authenticate(_ context.Context, pool, instance uuid.UUID, serial string) (tunnel.Gateway, error) {
	g.n.Add(1)
	return tunnel.Gateway{ID: pool, InstanceID: instance, CertSerial: serial}, nil
}

// TestListenLostChecksEveryCall: while the LISTEN connection is down, each call
// of a gateway is checked in the database, since the removal of an instance
// would not be heard; with the connection a check is cached.
func TestListenLostChecksEveryCall(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	s := newStage4(t, logger)
	login := dbtest.LoginPool(t, s.pool)
	hub, checks := tunnel.NewHub(), &countedGateways{}
	deps := newTunnelDeps(s.d, metrics.NewRegistry(), logger)
	deps.Gateways = checks
	mux := http.NewServeMux()
	tunnel.New(deps, hub).Mount(mux)
	srv := httptest.NewUnstartedServer(mux)
	var err error
	srv.TLS, err = s.d.CA.ServerTLS([]string{"127.0.0.1"})
	require.NoError(t, err)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	key, csr := newCSR(t)
	cert, err := s.d.CA.IssueClient(csr, tlsca.GatewayCN(uuid.New(), uuid.New()), time.Hour)
	require.NoError(t, err)
	client, closeClient := tunnelClient(t, srv.URL, s.d.CA.RootPEM(), withCert(t, key, cert))
	t.Cleanup(closeClient)
	checked := func() bool { // whether a call was checked; its answer does not matter
		before := checks.n.Load()
		_, _ = client.PinHostKey(t.Context(), connect.NewRequest(&gatewayv1.PinHostKeyRequest{}))
		return checks.n.Load() > before
	}

	var listens atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	reload := func(context.Context) error { return nil }
	done := listenNotify(ctx, s.pool, hub, s.d.Plans, reload, func() { listens.Add(1) }, reload, s.d.Keys, &subscriptions{}, logger)
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool { return listens.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
	require.True(t, checked())
	require.False(t, checked(), "cached")

	_, err = login.Exec(t.Context(), "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND query LIKE 'LISTEN%'")
	require.NoError(t, err)
	require.Eventually(t, checked, 5*time.Second, time.Millisecond)
	for range 3 {
		require.True(t, checked())
	}
	require.EqualValues(t, 1, listens.Load(), "the connection is still down")
	require.Eventually(t, func() bool { return listens.Load() == 2 }, 5*time.Second, 5*time.Millisecond)
	checked()
	require.False(t, checked(), "cached again")
}
