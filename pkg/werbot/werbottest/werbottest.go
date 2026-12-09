// Package werbottest runs werbot-server in the test process for the tests of
// modules: a database with the module migrations (DB), a server with its
// owner and an optional license and embedded gateway (Start), and the
// server entry with a test license issuer (Run). Production code never
// imports it: its license issuer key "test" exists only in this process.
package werbottest

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/app"
	"github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/sdk"
)

// licenseWait bounds how long a license change takes to reach the server.
const licenseWait = 5 * time.Second

// The license issuer "test" of Start: its key pair exists only in this process.
var issuerPub, issuerKey, _ = ed25519.GenerateKey(nil)

// Options configure Start.
type Options struct {
	Features  []sdk.Feature // licensed features; empty: no license
	ExpiresAt time.Time     // license expiry; zero: a year from now
	// Gateway also runs an instance of the gateway pool "local" in the
	// server process (server --with-gateway).
	Gateway bool
	// LocalTargets lets that gateway dial loopback, link-local and
	// unspecified target addresses (WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true),
	// so a test reaches targets on 127.0.0.1; by default it refuses them.
	LocalTargets bool
}

// Server is one werbot-server started by Start.
type Server struct {
	URL            string        // http://127.0.0.1:<port>
	Pool           *pgxpool.Pool // its database
	Client         *http.Client  // signed in as the owner
	OrgID, OwnerID uuid.UUID
	GatewaySSHAddr string // the SSH address of the embedded gateway; "" without Options.Gateway
}

// DB is a fresh database with the core migrations and those of the modules
// registered in sdk.
func DB(t testing.TB) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.New(t)
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, modules.Migrate(context.Background(), sqlDB, sdk.Modules()))
	return pool
}

// Run runs the werbot-server command line in args (none: server) with the
// license issuer "test" holding issuer, for a server process of end-to-end
// tests. Feed downloads stay off for the whole process.
func Run(ctx context.Context, args []string, getenv func(string) string, issuer ed25519.PublicKey) error {
	if len(args) == 0 {
		args = []string{"server"}
	}
	app.DisableFeedDownloads()
	return app.RunWithOptions(ctx, args, getenv, os.Stdout, app.Options{LicenseKeys: map[string]ed25519.PublicKey{"test": issuer}})
}

// Start runs one werbot-server with the modules registered in sdk on a fresh
// database, sets its owner up and, with opts.Features, its license. With
// opts.Gateway it returns once the pool "local" has an online instance. The
// test cleanup stops the server within 10s. Feed downloads stay off for the
// whole process.
func Start(t testing.TB, opts Options) *Server {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	vars := serverEnv(t, dbURL)
	if opts.LocalTargets {
		vars["WERBOT_LOCAL_POOL_ALLOW_LOOPBACK"] = "true"
	}
	app.DisableFeedDownloads()
	args := []string{"server"}
	if opts.Gateway {
		args = append(args, "--with-gateway")
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	var runErr error
	go func() {
		defer close(stopped)
		runErr = app.RunWithOptions(ctx, args, func(k string) string { return vars[k] }, io.Discard,
			app.Options{LicenseKeys: map[string]ed25519.PublicKey{"test": issuerPub}})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
			if runErr != nil {
				t.Errorf("werbottest: server: %v", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("werbottest: server did not stop within 10s")
		}
	})
	s := &Server{URL: "http://" + vars["WERBOT_HTTP_ADDR"], Pool: pool}
	waitFor(t, stopped, 30*time.Second, "server ready", func() bool {
		res, err := http.Get(s.URL + "/readyz")
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	})
	s.setup(t)
	if opts.Gateway {
		s.GatewaySSHAddr = vars["WERBOT_GATEWAY_SSH_ADDR"]
		waitFor(t, stopped, 30*time.Second, `gateway pool "local" online`, s.gatewayOnline)
	}
	if len(opts.Features) > 0 {
		expires := opts.ExpiresAt
		if expires.IsZero() {
			expires = time.Now().AddDate(1, 0, 0)
		}
		s.SetLicense(t, opts.Features, expires)
	}
	return s
}

// waitFor polls cond until it holds; it fails the test after d or when the
// server stopped.
func waitFor(t testing.TB, stopped <-chan struct{}, d time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		select {
		case <-stopped:
			t.Fatalf("werbottest: server stopped before %s", what)
		default:
		}
		if cond() {
			return
		}
	}
	t.Fatalf("werbottest: no %s within %s", what, d)
}

// setup creates the owner and the organization and signs the owner in.
func (s *Server) setup(t testing.TB) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	s.Client = &http.Client{Jar: jar}
	auth := werbotv1connect.NewAuthServiceClient(s.Client, s.URL)
	ctx := context.Background()
	_, err = auth.Setup(ctx, connect.NewRequest(&werbotv1.SetupRequest{ //nolint:gosec // the owner of a throwaway test server
		Email: "owner@example.com", Login: "owner", Name: "Owner", Password: "werbottest owner password", OrganizationName: "Acme"}))
	require.NoError(t, err)
	me, err := auth.GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	s.OwnerID = uuid.MustParse(me.Msg.GetUser().GetId())
	s.OrgID = uuid.MustParse(me.Msg.GetOrganization().GetId())
}

// gatewayOnline reports whether the pool "local" has an online instance.
func (s *Server) gatewayOnline() bool {
	res, err := werbotv1connect.NewGatewayServiceClient(s.Client, s.URL).ListGateways(context.Background(),
		connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	if err != nil {
		return false
	}
	for _, g := range res.Msg.GetGateways() {
		if g.GetName() == "local" && slices.ContainsFunc(g.GetInstances(), (*werbotv1.GatewayInstance).GetOnline) {
			return true
		}
	}
	return false
}

// SetLicense stores a license of features expiring at expiresAt, signed by
// the issuer "test", in place of the current one; an expired license too,
// which LicenseService refuses. It notifies the replicas and waits up to 5s
// for GetFeatures to answer it.
func (s *Server) SetLicense(t testing.TB, features []sdk.Feature, expiresAt time.Time) {
	t.Helper()
	p := license.Payload{V: 1, ID: "werbottest-" + uuid.NewString()[:8], KID: "test", Customer: "werbottest",
		IssuedAt: expiresAt.AddDate(-1, 0, 0), ExpiresAt: expiresAt}
	for _, f := range features {
		p.Features = append(p.Features, string(f))
	}
	ctx := context.Background()
	require.NoError(t, pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT id::text FROM installation").Scan(&p.Aud); err != nil {
			return err
		}
		tok, err := license.Sign(p, issuerKey)
		if err != nil {
			return err
		}
		_, payload, sig, err := license.Parse(tok)
		if err != nil {
			return err
		}
		return changeLicense(ctx, tx, "INSERT INTO license (id, payload, signature, kid, state) VALUES ($1, $2, $3, $4, $5)",
			p.ID, payload, sig, p.KID, string(license.StateAt(&p, time.Now()).Status))
	}))
	s.waitLicense(t, license.StateAt(&p, time.Now()).Status, p.Features)
}

// DeleteLicense removes the license, notifies the replicas and waits up to
// 5s for GetFeatures to answer none.
func (s *Server) DeleteLicense(t testing.TB) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error { return changeLicense(ctx, tx, "") }))
	s.waitLicense(t, license.StatusNone, nil)
}

// changeLicense deletes the license, runs insert (none: "") and notifies
// every replica in tx.
func changeLicense(ctx context.Context, tx pgx.Tx, insert string, args ...any) error {
	_, err := tx.Exec(ctx, "DELETE FROM license")
	if err == nil && insert != "" {
		_, err = tx.Exec(ctx, insert, args...)
	}
	if err == nil {
		_, err = tx.Exec(ctx, "SELECT pg_notify('werbot_license_changed', '')")
	}
	return err
}

// waitLicense waits up to 5s for GetFeatures to answer status and features.
func (s *Server) waitLicense(t testing.TB, status license.Status, features []string) {
	t.Helper()
	waitFor(t, nil, licenseWait, "license "+string(status), func() bool {
		f, err := s.features(context.Background())
		return err == nil && f.GetStatus() == string(status) && slices.Equal(f.GetFeatures(), features)
	})
}

func (s *Server) features(ctx context.Context) (*werbotv1.GetFeaturesResponse, error) {
	res, err := werbotv1connect.NewSystemServiceClient(s.Client, s.URL).GetFeatures(ctx, connect.NewRequest(&werbotv1.GetFeaturesRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// coreQueues are the queues of the core job kinds a module test runs.
var coreQueues = map[string]string{"idp.recheck": jobs.QueueIdP, "approval.expire": jobs.QueueMaintenance}

// RunJob inserts the module job kind ("<module>.<name>") with args in the
// queue ee_<module>, or a core kind of coreQueues in its core queue, and
// returns its state once it is neither available nor running, or after wait.
func (s *Server) RunJob(t testing.TB, kind string, args any, wait time.Duration) string {
	t.Helper()
	module, _, ok := strings.Cut(kind, ".")
	require.True(t, ok, "werbottest: job kind %q has no module", kind)
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	client, err := river.NewClient(riverpgxv5.New(s.Pool), &river.Config{})
	require.NoError(t, err)
	ctx := context.Background()
	queue, ok := coreQueues[kind]
	if !ok {
		queue = "ee_" + module
	}
	res, err := client.Insert(ctx, modules.JobArgs(kind, raw), &river.InsertOpts{Queue: queue})
	require.NoError(t, err)
	var state string
	for deadline := time.Now().Add(wait); ; time.Sleep(50 * time.Millisecond) {
		err := s.Pool.QueryRow(ctx, "SELECT state FROM river_job WHERE id = $1", res.Job.ID).Scan(&state)
		require.NoError(t, err)
		if (state != "available" && state != "running") || !time.Now().Before(deadline) {
			return state
		}
	}
}
