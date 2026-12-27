package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// licenseWait bounds how long a license change takes to reach the grants of
// every replica and gateway.
const licenseWait = 5 * time.Second

func TestEEWithoutLicenseIsCommunity(t *testing.T) {
	compatTicks.Store(0)
	compatLeads.Store(0)
	s, hc := startStackEnv(t, nil)
	started := time.Now()

	f := features(t, hc, s.url)
	assert.Equal(t, "enterprise", f.GetEdition(), "a build with modules")
	assert.Equal(t, "none", f.GetStatus())
	assert.Empty(t, f.GetFeatures())

	// the core works as without modules
	s.addResource(t, "srv", "ssh")
	list, err := s.api.res.ListResources(context.Background(), connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	assert.Len(t, list.Msg.GetResources(), 1)
	require.Eventually(t, func() bool {
		out, code := s.exec(t, s.gwSSH, "alice+srv", "echo hello")
		return out == "hello\n" && code == 0
	}, settle, 100*time.Millisecond)

	code, body := compatCall(t, hc, s.url, "Get")
	assert.Equal(t, http.StatusForbidden, code)
	assert.Contains(t, body, "feature not licensed")
	time.Sleep(time.Until(started.Add(3 * time.Second)))
	assert.Zero(t, compatTicks.Load(), "no periodic job without a grant")
	assert.Zero(t, compatLeads.Load(), "no leader without a grant")
	assert.Zero(t, s.count(t, `SELECT count(*) FROM river_queue WHERE name LIKE 'ee\_%'`), "no module queue")
	assert.Zero(t, leaderLocks(t, s.pool), "no leader lock")
}

func TestGrantGainedAndLostAtRuntime(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	r := startLicensed(t, dbURL)
	hc := ownerOf(t, r.api)
	code, _ := compatCall(t, hc, r.api, "Get")
	require.Equal(t, http.StatusForbidden, code)
	compatTicks.Store(0)
	compatLeads.Store(0)

	lic := werbotv1connect.NewLicenseServiceClient(hc, r.api)
	_, err := lic.SetLicense(context.Background(), connect.NewRequest(&werbotv1.SetLicenseRequest{
		Token: signLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))}))
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		code, _ := compatCall(t, hc, r.api, "Get")
		assert.Equal(c, http.StatusOK, code)
		assert.Positive(c, compatTicks.Load(), "the periodic job runs")
		assert.Equal(c, 1, leaderLocks(t, pool), "the leader holds its lock")
	}, licenseWait, 100*time.Millisecond)
	assert.EqualValues(t, 1, compatLeads.Load())

	_, err = lic.DeleteLicense(context.Background(), connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		code, body := compatCall(t, hc, r.api, "Get")
		assert.Equal(c, http.StatusForbidden, code)
		assert.Contains(c, body, "feature not licensed")
		assert.Zero(c, leaderLocks(t, pool), "the leader let its lock go")
		assert.True(c, queuePaused(t, pool), "the module queue is paused")
	}, licenseWait, 100*time.Millisecond)
}

func TestExpiredLicenseFreezesConfiguration(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	r := startLicensed(t, dbURL)
	hc := ownerOf(t, r.api)
	storeLicense(t, pool, []string{"saml"}, time.Now().Add(-15*24*time.Hour))
	waitStatus(t, hc, r.api, "expired")

	code, _ := compatCall(t, hc, r.api, "Get")
	assert.Equal(t, http.StatusOK, code, "reads keep working")
	code, body := compatCall(t, hc, r.api, "Set")
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, body, "license expired")
	ticks := compatTicks.Load()
	require.Eventually(t, func() bool { return compatTicks.Load() > ticks }, licenseWait, 100*time.Millisecond,
		"background work goes on after expiry")

	insertJob(t, pool, system.LicenseCheckArgs{})
	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, sys.QueryRow(context.Background(), `SELECT count(*) FROM audit_event
			WHERE action = 'license.state' AND data->>'from' = 'valid' AND data->>'to' = 'expired'`).Scan(&n))
		return n == 1
	}, licenseWait, 100*time.Millisecond, "license.check records the expiry")
}

func TestGraceKeepsConfiguration(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	r := startLicensed(t, dbURL)
	hc := ownerOf(t, r.api)
	storeLicense(t, pool, []string{"saml"}, time.Now().Add(-24*time.Hour))
	waitStatus(t, hc, r.api, "grace")

	code, _ := compatCall(t, hc, r.api, "Set")
	assert.Equal(t, http.StatusOK, code, "configuration changes until the grace period ends")
}

func TestLicenseChangeAcrossReplicas(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	a := startLicensed(t, dbURL)
	hc := ownerOf(t, a.api)
	b := startReplicaOf(t, dbURL, a.api) // the session cookie works on both: one database, one host
	code, _ := compatCall(t, hc, b.api, "Get")
	require.Equal(t, http.StatusForbidden, code)

	_, err := werbotv1connect.NewLicenseServiceClient(hc, a.api).SetLicense(context.Background(),
		connect.NewRequest(&werbotv1.SetLicenseRequest{Token: signLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		code, _ := compatCall(t, hc, b.api, "Get")
		return code == http.StatusOK
	}, licenseWait, 50*time.Millisecond, "B picks up the license set through A")

	_, err = werbotv1connect.NewLicenseServiceClient(hc, b.api).DeleteLicense(context.Background(),
		connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		code, body := compatCall(t, hc, a.api, "Get")
		return code == http.StatusForbidden && strings.Contains(body, "feature not licensed")
	}, licenseWait, 50*time.Millisecond, "A drops the license deleted through B")
}

func TestLicenseChangeResendsSnapshot(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	compatGateway.Store(nil)
	r := startLicensed(t, dbURL, "--with-gateway")
	hc := ownerOf(t, r.api)
	localPool(t, werbotv1connect.NewGatewayServiceClient(hc, r.api), 1, 30*time.Second)
	gh := compatGateway.Load()
	require.NotNil(t, gh, "the embedded gateway runs InitGateway")
	assert.Equal(t, sdk.Grant{}, (*gh).License(sdk.FeatureSAML))
	// The instance's first tunnel connection rebuilds the organization's
	// snapshots after SnapshotDebounce: let that pass, so that only the
	// license change can carry the grant.
	time.Sleep(2 * tunnel.SnapshotDebounce)

	lic := werbotv1connect.NewLicenseServiceClient(hc, r.api)
	_, err := lic.SetLicense(context.Background(), connect.NewRequest(&werbotv1.SetLicenseRequest{
		Token: signLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return (*gh).License(sdk.FeatureSAML) == sdk.Grant{Enforce: true, Configure: true} },
		licenseWait, 50*time.Millisecond, "the connected instance gets the grant")

	_, err = lic.DeleteLicense(context.Background(), connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return (*gh).License(sdk.FeatureSAML) == sdk.Grant{} },
		licenseWait, 50*time.Millisecond, "and loses it")
}

// The edge answers a run token on module paths before the module host.
func TestModulePathsRefuseAgentTokens(t *testing.T) {
	r := startAgentRig(t)
	run := r.runToken(t, "claude")
	call := func(method, path, auth string) (int, string) {
		req, err := http.NewRequest(method, r.base+path, strings.NewReader("{}"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+auth)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return res.StatusCode, string(body)
	}

	code, body := call(http.MethodGet, "/api/ee/compat/x", r.token)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, "feature not licensed\n", body, "the owner's token reaches the module host")
	for _, p := range [][2]string{{http.MethodPost, "/werbot.ee.v1.X/Y"}, {http.MethodPost, "/werbot.ee.v1.CompatService/Get"},
		{http.MethodGet, "/api/ee/compat/x"}} {
		code, body := call(p[0], p[1], run)
		assert.Equal(t, http.StatusForbidden, code, p[1])
		assert.Equal(t, "not allowed for agent tokens\n", body, p[1])
	}
}

// A build without modules is Community; with them (the tests above) enterprise.
func TestServeWithoutModulesIsCommunity(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t), Env: "development"}
	startServe(t, cfg, pool, nil, nil, slog.New(slog.DiscardHandler))
	base := "http://" + cfg.HTTPAddr
	f := features(t, ownerOf(t, base), base)
	assert.Equal(t, "community", f.GetEdition())
	assert.Equal(t, "none", f.GetStatus())
}

// A module whose granted background work cannot start stops serve before it
// answers anything; the same module with a valid queue serves.
func TestServeFailsWhenModuleCannotStart(t *testing.T) {
	pool, _ := dbtest.New(t)
	module := func(workers int) []sdk.Module {
		return []sdk.Module{{Name: "queued", Workers: workers, Init: func(_ context.Context, h sdk.Host) error {
			h.Jobs().AddWorker("queued.job", func(context.Context, json.RawMessage) error { return nil })
			return nil
		}}}
	}
	cfg := config.Config{HTTPAddr: freeAddr(t)}
	startServe(t, cfg, pool, module(1), nil, slog.New(slog.DiscardHandler))()

	cfg = config.Config{HTTPAddr: freeAddr(t)}
	withTestDefaults(t, &cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // a server that starts returns nil then
	defer cancel()
	err := serve(ctx, cfg, slog.New(slog.DiscardHandler), pool, module(-1), nil, testServeOpts(t, cfg, pool))
	require.ErrorContains(t, err, `module "queued"`)
	_, err = net.Dial("tcp", cfg.HTTPAddr)
	assert.Error(t, err, "nothing listens")
}

// A module job kind a core worker has (license.check, usage.prune) fails
// serve at Init: the core jobs are registered before the modules.
func TestServeRefusesCoreJobKind(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t)}
	withTestDefaults(t, &cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, kind := range []string{"license.check", "usage.prune"} {
		name, _, _ := strings.Cut(kind, ".")
		mods := []sdk.Module{{Name: name, Init: func(_ context.Context, h sdk.Host) error {
			h.Jobs().AddWorker(kind, func(context.Context, json.RawMessage) error { return nil })
			return nil
		}}}
		err := serve(ctx, cfg, slog.New(slog.DiscardHandler), pool, mods, nil, testServeOpts(t, cfg, pool))
		require.ErrorContains(t, err, `module "`+name+`": init: sdk: job kind "`+kind+`"`)
	}
}

// compatCall posts an empty Connect JSON request to CompatService/method.
func compatCall(t *testing.T, hc *http.Client, base, method string) (int, string) {
	t.Helper()
	res, err := hc.Post(base+"/werbot.ee.v1.CompatService/"+method, "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(body)
}

// features is GetFeatures of the caller of hc.
func features(t *testing.T, hc *http.Client, base string) *werbotv1.GetFeaturesResponse {
	t.Helper()
	res, err := werbotv1connect.NewSystemServiceClient(hc, base).GetFeatures(context.Background(),
		connect.NewRequest(&werbotv1.GetFeaturesRequest{}))
	require.NoError(t, err)
	return res.Msg
}

// waitStatus waits until GetFeatures answers the license status.
func waitStatus(t *testing.T, hc *http.Client, base, status string) {
	t.Helper()
	require.Eventually(t, func() bool { return features(t, hc, base).GetStatus() == status }, licenseWait, 50*time.Millisecond)
}

// insertJob enqueues args for the server's River client.
func insertJob(t *testing.T, pool *pgxpool.Pool, args river.JobArgs) {
	t.Helper()
	c, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	require.NoError(t, err)
	_, err = c.Insert(context.Background(), args, nil)
	require.NoError(t, err)
}
