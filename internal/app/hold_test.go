package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// heldWait is how long the tests look at a held server that must do nothing: three
// ticks of the module compat.
const heldWait = 3 * time.Second

// heldServer is a held server on a database, which acts after release.
type heldServer struct {
	cfg     config.Config
	api     string
	release func()
	cancel  context.CancelFunc
	done    chan error // of serve
}

// startHeld runs serve with mods in a held server; edit changes its options.
func startHeld(t *testing.T, pool *pgxpool.Pool, mods []sdk.Module, edit func(*serveOpts)) *heldServer {
	t.Helper()
	httpAddr := freeAddr(t)
	cfg := config.Config{HTTPAddr: httpAddr, PublicURL: "http://" + httpAddr, Env: "development", WebEmbedded: true}
	withTestDefaults(t, &cfg)
	o := testServeOpts(t, cfg, pool)
	o.LicenseKeys = testLicenseKeys
	released, release := context.WithCancel(context.Background())
	o.Hold = func(ctx context.Context) bool {
		select {
		case <-released.Done():
			return true
		case <-ctx.Done():
			return false
		}
	}
	if edit != nil {
		edit(&o)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &heldServer{cfg: cfg, api: "http://" + httpAddr, release: release, cancel: cancel, done: make(chan error, 1)}
	go func() {
		defer close(s.done)
		s.done <- serve(ctx, cfg, slog.New(slog.DiscardHandler), pool, mods, fstest.MapFS{}, o)
	}()
	t.Cleanup(func() { cancel(); release(); <-s.done })
	waitHealthz(t, httpAddr, s.done)
	return s
}

// stop stops the server and expects it to return nil within 10s.
func (s *heldServer) stop(t *testing.T) {
	t.Helper()
	s.cancel()
	assert.NoError(t, s.ended(t))
}

// ended is the error of serve, which has 10s to return.
func (s *heldServer) ended(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not return within 10s")
		return nil
	}
}

// riverRan reports whether a River client has started on the database: each one
// writes its queues.
func riverRan(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	return countRows(t, dbtest.SystemPool(t, pool), "SELECT count(*) FROM river_queue") > 0
}

const (
	jobsWaiting = "SELECT count(*) FROM river_job WHERE state = 'available' AND attempt = 0"
	jobsTouched = "SELECT count(*) FROM river_job WHERE state <> 'available' OR attempt > 0"
)

// outboundServer runs `werbot-server server` on dbURL with WERBOT_OUTBOUND, trusting
// testLicenseKey.
func outboundServer(t *testing.T, dbURL, outbound string) replica {
	t.Helper()
	httpAddr := freeAddr(t)
	return startRunWith(t, []string{"server"}, env(map[string]string{
		"WERBOT_DATABASE_URL": dbURL, "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": "http://" + httpAddr,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(),
		"WERBOT_ENV": "development", "WERBOT_OUTBOUND": outbound,
	}), Options{LicenseKeys: testLicenseKeys}).healthy(t)
}

// With WERBOT_OUTBOUND=off no job runs and no module leader starts, while the API
// works and queues jobs. The next server without the variable does all of it.
func TestOutboundOff(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	storeLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))
	compatTicks.Store(0)
	compatLeads.Store(0)
	r := outboundServer(t, dbURL, "off")
	hc := ownerOf(t, r.api)
	code, _ := compatCall(t, hc, r.api, "Get")
	assert.Equal(t, http.StatusOK, code, "the license works")
	_, err := werbotv1connect.NewMemberServiceClient(hc, r.api).InviteMember(t.Context(), connect.NewRequest(
		&werbotv1.InviteMemberRequest{Email: "nina@example.com", Role: werbotv1.Role_ROLE_MEMBER}))
	require.NoError(t, err)
	insertJob(t, pool, system.LicenseCheckArgs{})
	queued := countRows(t, sys, jobsWaiting)
	require.GreaterOrEqual(t, queued, 2, "the mail of the core and the job")

	time.Sleep(heldWait)
	assert.Zero(t, countRows(t, sys, jobsTouched), "no job ran")
	assert.False(t, riverRan(t, pool))
	assert.Zero(t, compatTicks.Load(), "no periodic job of the module")
	assert.Zero(t, compatLeads.Load(), "no leader of the module")
	r.stop()
	assert.Zero(t, countRows(t, sys, jobsTouched), "the stop runs none either")

	outboundServer(t, dbURL, "")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, countRows(t, sys, "SELECT count(*) FROM river_job WHERE kind IN ('send_email', 'license.check') AND state = 'completed'"), 2)
		assert.Positive(c, compatTicks.Load())
		assert.Positive(c, compatLeads.Load())
	}, 15*time.Second, 100*time.Millisecond)
}

// After the release River, the modules and the tunnel work in the same process.
func TestHoldRelease(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	storeLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))
	compatTicks.Store(0)
	compatLeads.Store(0)
	s := startHeld(t, pool, sdk.Modules(), nil)
	token := joinToken(t, ownerOf(t, s.api), s.api)
	insertJob(t, pool, system.LicenseCheckArgs{})
	enrollSvc := werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, s.api)
	requireHeld(t, tryEnroll(t, enrollSvc, token))
	time.Sleep(heldWait)
	require.False(t, riverRan(t, pool))
	require.Zero(t, compatTicks.Load()+compatLeads.Load())

	s.release()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, countRows(t, sys, "SELECT count(*) FROM river_job WHERE kind = 'license.check' AND state = 'completed'"))
		assert.Positive(c, compatTicks.Load())
		assert.EqualValues(c, 1, compatLeads.Load())
		assert.NoError(c, tryEnroll(t, enrollSvc, token))
	}, 15*time.Second, 100*time.Millisecond)
	snap, _ := openStream(t, enroll(t, enrollSvc, token).client)
	assert.NotEmpty(t, snap.GetVersion())
	s.stop(t)
}

// A license that is loaded in a held installation reaches the other replica; its
// module answers there and does nothing by itself.
func TestHeldLicenseReachesReplica(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	compatLeads.Store(0)
	a, b := outboundServer(t, dbURL, "off"), outboundServer(t, dbURL, "off")
	hc := ownerOf(t, a.api)
	code, _ := compatCall(t, hc, b.api, "Get")
	require.Equal(t, http.StatusForbidden, code)
	_, err := werbotv1connect.NewLicenseServiceClient(hc, a.api).SetLicense(t.Context(), connect.NewRequest(
		&werbotv1.SetLicenseRequest{Token: signLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		code, _ := compatCall(t, hc, b.api, "Get")
		return code == http.StatusOK
	}, licenseWait, 50*time.Millisecond)
	assert.Zero(t, compatLeads.Load())
	assert.False(t, riverRan(t, pool))
}

// workModule is the module "work": its worker counts what it runs, its license hook
// is hook, and host gets its sdk.Host.
func workModule(workers int, ran *atomic.Int64, host *sdk.Host, hook func(context.Context)) sdk.Module {
	return sdk.Module{Name: "work", Workers: workers, Init: func(_ context.Context, h sdk.Host) error {
		*host = h
		h.Jobs().AddWorker("work.job", func(context.Context, json.RawMessage) error { ran.Add(1); return nil })
		h.OnLicenseChange(hook)
		return nil
	}}
}

func noHook(context.Context) {}

// A module queues a job in a held server; it runs once, after the release.
func TestModuleInsertWhileHeld(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	org := dbtest.Org(t, pool)
	var ran atomic.Int64
	var host sdk.Host
	s := startHeld(t, pool, []sdk.Module{workModule(1, &ran, &host, noHook)}, nil)
	require.NoError(t, dbx.InOrg(t.Context(), pool, org, uuid.Nil, func(tx pgx.Tx) error {
		return host.Jobs().Insert(t.Context(), tx, "work.job", map[string]any{"org_id": org}, sdk.InsertOpts{})
	}))
	time.Sleep(time.Second)
	assert.Zero(t, ran.Load())
	assert.Equal(t, 1, countRows(t, sys, jobsWaiting))

	s.release()
	require.Eventually(t, func() bool { return ran.Load() == 1 }, 10*time.Second, 50*time.Millisecond)
	s.stop(t)
	assert.EqualValues(t, 1, ran.Load())
}

// A module that cannot start after the release ends the server, as at a usual start.
func TestHoldLateStartFails(t *testing.T) {
	pool, _ := dbtest.New(t)
	var ran atomic.Int64
	var host sdk.Host
	s := startHeld(t, pool, []sdk.Module{workModule(-1, &ran, &host, noHook)}, nil)
	select {
	case err := <-s.done:
		t.Fatalf("a held server starts no module: %v", err)
	case <-time.After(time.Second):
	}
	s.release()
	require.ErrorContains(t, s.ended(t), `module "work"`)
}

// The time that gateways have to come back before their sessions count as lost begins
// with the jobs, after the release, and before the first of them can run.
func TestHoldStartsSessionGrace(t *testing.T) {
	pool, _ := dbtest.New(t)
	logger := slog.New(slog.DiscardHandler)
	s := stage4Of(t, pool, logger).d
	require.NoError(t, loadLicenses(t.Context(), config.Config{}, pool, s, nil, logger))
	begun := func() bool { return !reflect.ValueOf(s.Sessions).Elem().FieldByName("jobsClock").IsZero() }
	var ran atomic.Int64
	var work sdk.Host
	atStart := false // as seen by the hook of a module, which runs while River already works
	mods := []sdk.Module{workModule(1, &ran, &work, func(context.Context) { atStart = begun() })}
	host, err := initModules(t.Context(), http.NewServeMux(), pool, s, mods, &subscriptions{}, metrics.NewRegistry(), 0, safehttp.Allow{}, logger)
	require.NoError(t, err)
	released := make(chan struct{})
	s.hold = newHold(func(context.Context) bool { <-released; return true })
	ctx, cancel := context.WithCancel(context.Background())
	licensing, err := startBackground(ctx, ctx, host, s, tunnel.NewHub())
	require.NoError(t, err)
	assert.False(t, begun())
	close(released)
	s.hold.settle(t.Context())
	assert.True(t, atStart)
	assert.False(t, s.hold.held())
	cancel()
	<-licensing
	require.NoError(t, s.Jobs.Stop(context.Background()))
}
