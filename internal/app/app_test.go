package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"regexp"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// Valid stage 3 values: Load requires both.
const (
	testPublicURL = "http://localhost:8080"
	testSecretKey = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=" //nolint:gosec // test key, not a credential
)

// TestMain points the feed jobs at a closed port: serve runs them on start
// and they must neither reach the network nor hold River's Stop. The embedded
// gateway looks for the first organization every 100ms instead of 5s.
func TestMain(m *testing.M) {
	DisableFeedDownloads()
	orgPollInterval = 100 * time.Millisecond
	os.Exit(m.Run())
}

// withTestDefaults fills what serve requires when a test built cfg by hand:
// the secret key, the public URL, a free tunnel address and a temp data dir.
func withTestDefaults(t *testing.T, cfg *config.Config) {
	t.Helper()
	if len(cfg.SecretKey) == 0 {
		cfg.SecretKey = bytes.Repeat([]byte{1}, 32)
	}
	if cfg.PublicURL == "" {
		cfg.PublicURL = testPublicURL
	}
	if cfg.GatewayAddr == "" {
		cfg.GatewayAddr = freeAddr(t)
	}
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	if cfg.InternalAddr == "" { // as startRun: the default :8444 is shared by every server
		cfg.InternalAddr = freeAddr(t)
		cfg.InternalURL = "https://" + cfg.InternalAddr
	}
	cfg.WebURL = cmp.Or(cfg.WebURL, cfg.PublicURL) // as config.Load
}

// testServeOpts loads the tunnel CA and the signers as bootstrap does for werbot server.
func testServeOpts(t *testing.T, cfg config.Config, pool *pgxpool.Pool) serveOpts {
	t.Helper()
	box, err := secretbox.New(cfg.SecretKey, nil)
	require.NoError(t, err)
	ca, err := tlsca.LoadOrCreate(context.Background(), tlsca.PostgresStore(pool), box)
	require.NoError(t, err)
	signer, err := session.LoadSigner(context.Background(), pool, box)
	require.NoError(t, err)
	require.NoError(t, oauth.EnsureSigningKey(context.Background(), pool, box))
	return serveOpts{CA: ca, Signer: signer, Box: box}
}

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

// freeAddr is a loopback address for a server a test starts later. Its port is
// below the ports the system hands out itself (32768 and up on Linux, 49152 on
// macOS): no connection and no listener on port 0 takes it in between.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 100 {
		addr := fmt.Sprintf("127.0.0.1:%d", 20000+rand.IntN(12000)) //nolint:gosec // a port, not a secret
		if c, err := net.Dial("tcp", addr); err == nil {            // macOS lets a listener on 127.0.0.1 hide one on all addresses
			_ = c.Close()
			continue
		}
		if l, err := net.Listen("tcp", addr); err == nil {
			require.NoError(t, l.Close())
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := http.Get(url) //nolint:gosec // loopback test server
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(body)
}

// startServe runs serve in a goroutine, waits for /healthz (waitHealthz) and
// returns a stop func that cancels ctx and asserts serve returns nil within 10s.
func startServe(t *testing.T, cfg config.Config, pool *pgxpool.Pool, modules []sdk.Module, ui fs.FS, logger *slog.Logger) (stop func()) {
	t.Helper()
	return startServeKeys(t, cfg, pool, modules, ui, logger, nil)
}

// startServeKeys is startServe trusting the license issuers keys.
func startServeKeys(t *testing.T, cfg config.Config, pool *pgxpool.Pool, modules []sdk.Module, ui fs.FS, logger *slog.Logger,
	keys map[string]ed25519.PublicKey) (stop func()) {
	t.Helper()
	withTestDefaults(t, &cfg)
	o := testServeOpts(t, cfg, pool)
	o.LicenseKeys = keys
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, cfg, logger, pool, modules, ui, o)
	}()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("serve did not return within 10s")
		}
	}
	t.Cleanup(stop)
	waitHealthz(t, cfg.HTTPAddr, done)
	return stop
}

func TestRunVersion(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), []string{"version"}, env(nil), &out))
	assert.Equal(t, "werbot dev (commit none, built unknown)\n", out.String())
}

func TestRunServerMissingDatabaseURL(t *testing.T) {
	assert.NotPanics(t, func() {
		err := Run(context.Background(), []string{"server"}, env(nil), io.Discard)
		assert.ErrorContains(t, err, "WERBOT_DATABASE_URL")
	})
}

func TestRunServerUnreachableDB(t *testing.T) {
	start := time.Now()
	err := Run(context.Background(), []string{"server"}, env(map[string]string{
		"WERBOT_DATABASE_URL": "postgres://postgres@127.0.0.1:1/x?sslmode=disable",
		"WERBOT_HTTP_ADDR":    freeAddr(t),
		"WERBOT_PUBLIC_URL":   testPublicURL,
		"WERBOT_SECRET_KEY":   testSecretKey,
	}), io.Discard)
	assert.ErrorContains(t, err, "bootstrap")
	assert.Less(t, time.Since(start), 15*time.Second)
}

func TestRunMigrateTwice(t *testing.T) {
	pool, url := dbtest.New(t)
	getenv := env(map[string]string{"WERBOT_DATABASE_URL": url, "WERBOT_PUBLIC_URL": testPublicURL, "WERBOT_SECRET_KEY": testSecretKey})
	require.NoError(t, Run(context.Background(), []string{"migrate"}, getenv, io.Discard))
	require.NoError(t, Run(context.Background(), []string{"migrate"}, getenv, io.Discard))
	var ok bool
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT to_regclass('river_job') IS NOT NULL").Scan(&ok))
	assert.True(t, ok)
}

func TestServeHealthVersionShutdown(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true}
	stop := startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))

	code, body := get(t, "http://"+cfg.HTTPAddr+"/readyz")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "ok", body)

	_, err := werbotv1connect.NewSystemServiceClient(http.DefaultClient, "http://"+cfg.HTTPAddr).
		GetVersion(context.Background(), connect.NewRequest(&werbotv1.GetVersionRequest{}))
	require.NoError(t, err)

	stop()
}

func TestServeMetrics(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t), MetricsAddr: freeAddr(t), WebEmbedded: true}
	startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))

	var (
		code       int
		ctype, out string
	)
	require.Eventually(t, func() bool {
		res, err := http.Get("http://" + cfg.MetricsAddr + "/metrics")
		if err != nil {
			return false
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		code, ctype, out = res.StatusCode, res.Header.Get("Content-Type"), string(b)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "text/plain; version=0.0.4", ctype)
	assert.Contains(t, out, "# TYPE werbot_db_pool_acquired_conns gauge")
	assert.Regexp(t, regexp.MustCompile(`(?m)^werbot_db_pool_total_conns [1-9][0-9]*$`), out)

	code, _ = get(t, "http://"+cfg.HTTPAddr+"/metrics")
	assert.Equal(t, http.StatusNotFound, code)
}

func getHTML(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/html")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(body)
}

func TestServeWebNotEmbedded(t *testing.T) {
	pool, _ := dbtest.New(t)
	ui := fstest.MapFS{"index.html": {Data: []byte("<html>app</html>")}}

	cfg := config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true}
	stop := startServe(t, cfg, pool, nil, ui, slog.New(slog.DiscardHandler))
	code, body := getHTML(t, "http://"+cfg.HTTPAddr+"/")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "<html>app</html>", body)
	stop()

	cfg = config.Config{HTTPAddr: freeAddr(t), WebEmbedded: false}
	startServe(t, cfg, pool, nil, ui, slog.New(slog.DiscardHandler))
	code, _ = getHTML(t, "http://"+cfg.HTTPAddr+"/")
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = get(t, "http://"+cfg.HTTPAddr+"/healthz")
	assert.Equal(t, http.StatusOK, code)
	_, err := werbotv1connect.NewSystemServiceClient(http.DefaultClient, "http://"+cfg.HTTPAddr).
		GetVersion(context.Background(), connect.NewRequest(&werbotv1.GetVersionRequest{}))
	require.NoError(t, err)
}

func TestServeAddrInUse(t *testing.T) {
	pool, _ := dbtest.New(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = busy.Close() }()
	addr := busy.Addr().String()

	var logs bytes.Buffer
	cfg := config.Config{HTTPAddr: freeAddr(t), MetricsAddr: addr, WebEmbedded: true}
	withTestDefaults(t, &cfg)
	o := testServeOpts(t, cfg, pool)
	done := make(chan error, 1)
	go func() {
		done <- serve(context.Background(), cfg, slog.New(slog.NewTextHandler(&logs, nil)), pool, nil, fstest.MapFS{}, o)
	}()
	select {
	case err := <-done:
		assert.ErrorContains(t, err, addr)
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return on a busy address")
	}
	assert.NotContains(t, logs.String(), "server started")
}
