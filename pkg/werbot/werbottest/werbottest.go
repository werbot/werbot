// Package werbottest runs werbot-server in the test process for the tests of
// modules: a database with the module migrations (DB), a server with its
// owner and an optional license and embedded gateway (Start), and the
// server entry with a test license issuer (Run). Production code never
// imports it: its license issuer key "test" exists only in this process.
package werbottest

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/app"
	"github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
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
	// Log receives the server's JSON log lines; nil: io.Discard. The server
	// writes from its own goroutines while the test may read it.
	Log io.Writer
	// Plans is the source of organization plans; nil: none, every
	// organization may use all the license grants, without limits, unless a
	// module adds a source (Host.AddOrgPlans). Plans wins over that source,
	// which is never asked then. A *PlanMap can be changed with Server.SetPlan.
	Plans sdk.OrgPlans
	// Env adds variables to the environment of this server alone, such as
	// WERBOT_RECORDINGS_S3_* for a recordings bucket (a fake on loopback:
	// set the access and secret key too, else the AWS SDK looks for some).
	// The environment of the process does not change. A variable Start sets
	// itself (database, keys, addresses) fails the test.
	Env map[string]string
}

// Server is one werbot-server started by Start.
type Server struct {
	URL string // http://127.0.0.1:<port>
	// Pool is its database as werbot_system: the SQL of tests sees and
	// writes every organization. The server itself runs as werbot_app.
	Pool           *pgxpool.Pool
	Client         *http.Client // signed in as the owner
	OrgID, OwnerID uuid.UUID
	GatewaySSHAddr string // the SSH address of the embedded gateway; "" without Options.Gateway
	secretKey      string // WERBOT_SECRET_KEY of the server
	plans          sdk.OrgPlans
	log            *markLog
	licenses       atomic.Int64 // licenses stored beside plans
}

// DB is a fresh database with the core migrations and those of the modules
// registered in sdk. The module migrations run as werbot_owner on a
// db.OpenBootstrap pool, as in bootstrap; the returned pool runs as werbot_app.
func DB(t testing.TB) *pgxpool.Pool {
	t.Helper()
	pool, url := dbtest.New(t)
	owner, err := db.OpenBootstrap(context.Background(), url)
	require.NoError(t, err)
	defer owner.Close()
	sqlDB := stdlib.OpenDBFromPool(owner)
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
	app.DisableFeedDownloads()
	args := []string{"server"}
	if opts.Gateway {
		args = append(args, "--with-gateway")
	}
	log := &markLog{w: cmp.Or[io.Writer](opts.Log, io.Discard)}
	system := dbtest.SystemPool(t, pool)
	r := startServer(t, dbURL, system, args, log, opts.Plans, func(vars map[string]string) {
		if opts.LocalTargets {
			vars["WERBOT_LOCAL_POOL_ALLOW_LOOPBACK"] = "true"
		}
		if err := addEnv(vars, opts.Env); err != nil {
			t.Fatalf("%v", err)
		}
	})
	vars, stopped := r.vars, r.stopped
	s := &Server{URL: "http://" + vars["WERBOT_HTTP_ADDR"], Pool: system, secretKey: vars["WERBOT_SECRET_KEY"],
		plans: opts.Plans, log: log}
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
	waitUntil(t, stopped, d, what, cond)
	select {
	case <-stopped:
		t.Fatalf("werbottest: server stopped before %s", what)
	default:
	}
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

// coreQueues are the queues of the core job kinds a module test runs.
var coreQueues = map[string]string{"idp.recheck": jobs.QueueIdP, "approval.expire": jobs.QueueMaintenance,
	"orglife.reseal": jobs.QueueMaintenance, "orglife.purge": jobs.QueueMaintenance, "orglife.idle": jobs.QueueMaintenance}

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
