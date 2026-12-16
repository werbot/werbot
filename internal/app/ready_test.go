package app

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestReadyAfterAllListeners: once /readyz of `server --with-gateway` answers
// 200, every listener is bound — HTTP, internal (relay), gateway tunnel and
// the embedded gateway SSH port, which already accepts connections — so a
// port another process takes stops the server before it is ready, never
// after. serve closes the SSH listener when it returns.
func TestReadyAfterAllListeners(t *testing.T) {
	pool, _ := dbtest.New(t) // no organization: the embedded gateway waits for Setup
	httpAddr, sshAddr := freeAddr(t), freeAddr(t)
	cfg := config.Config{HTTPAddr: httpAddr, PublicURL: "http://" + httpAddr, Env: "development", WebEmbedded: true}
	withTestDefaults(t, &cfg)
	addrs := map[string]string{"http": httpAddr, "internal": cfg.InternalAddr, "gateway": cfg.GatewayAddr, "embedded gateway ssh": sshAddr}
	for name, addr := range addrs { // positive control: the probe binds each port while serve does not run
		requireFree(t, addr, name)
	}
	_, err := net.DialTimeout("tcp", sshAddr, time.Second)
	require.Error(t, err, "nothing accepts on the SSH port before serve")

	o := testServeOpts(t, cfg, pool)
	o.WithGateway, o.Getenv = true, env(map[string]string{"WERBOT_GATEWAY_SSH_ADDR": sshAddr})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, slog.New(slog.DiscardHandler), pool, nil, fstest.MapFS{}, o) }()
	require.Eventually(t, func() bool { return answers200(httpAddr, "/readyz") }, 10*time.Second, 5*time.Millisecond)

	for name, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			_ = ln.Close()
		}
		assert.ErrorIs(t, err, syscall.EADDRINUSE, "%s is bound once /readyz answers 200", name)
	}
	c, err := net.DialTimeout("tcp", sshAddr, time.Second)
	require.NoError(t, err, "the embedded gateway SSH port accepts once /readyz answers 200")
	_ = c.Close()

	cancel()
	require.NoError(t, waitErr(t, done))
	requireFree(t, sshAddr, "serve closed the SSH listener")
}

// answers200 reports whether path at addr answers 200.
func answers200(addr, path string) bool {
	res, err := http.Get("http://" + addr + path)
	if err != nil {
		return false
	}
	_ = res.Body.Close()
	return res.StatusCode == http.StatusOK
}

// waitHealthz polls /healthz at addr until it answers 200, for up to 30s (a
// loaded CI runner starts serve slowly). serve returning first ends the wait
// at once; its error goes back to done for the stop func to report.
func waitHealthz(t *testing.T, addr string, done chan error) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if answers200(addr, "/healthz") {
			return
		}
		select {
		case err := <-done:
			done <- err
			t.Fatal("serve returned before /healthz answered 200")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("/healthz at %s did not answer 200 within 30s", addr)
		}
	}
}

// requireFree binds addr and closes it again.
func requireFree(t *testing.T, addr, msg string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err, msg)
	require.NoError(t, ln.Close())
}

// TestEmbeddedGatewayRetryListensAgain: the first run of the embedded gateway
// serves on the listener serve bound; a run closes its listeners, so a retry
// runs without one and listens on WERBOT_GATEWAY_SSH_ADDR again.
func TestEmbeddedGatewayRetryListensAgain(t *testing.T) {
	pool, cfg, gws := embeddedSetup(t)
	old, oldRun := orgPollInterval, runGateway
	orgPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { orgPollInterval, runGateway = old, oldRun })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got []net.Listener // the SSH listener of each run
	runGateway = func(_ context.Context, c gateway.Config, _ *slog.Logger) error {
		got = append(got, c.SSHListener)
		if len(got) == 1 {
			return gateway.ErrCertExpired
		}
		cancel() // the server stops during the retry
		return nil
	}
	err = runEmbeddedGateway(ctx, cfg, env(nil), ln, pool, nil, gws, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Same(t, ln, got[0], "the first run serves on the listener bound by serve")
	assert.Nil(t, got[1], "a retry listens again")
}
