package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/system"
)

// TestTemplateCopyIsHeld: a server on a copy of the database is held and leaves the
// waiting job alone, though it has the address of the original, which goes on.
func TestTemplateCopyIsHeld(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	markSetUp(t, dbtest.SystemPool(t, pool))
	s := startMarked(t, dbURL, testPublicURL, nil)
	s.requireActs(t)
	lines := said(t, s.log.String(), "installation recorded")
	require.Len(t, lines, 1)
	assert.Equal(t, "localhost:8080", lines[0]["address"])
	s.stop()
	insertJob(t, pool, system.LicenseUsageArgs{})
	const waiting = "SELECT count(*) FROM river_job WHERE kind = 'license.usage' AND state = 'available'"
	copied, copyURL := dbtest.Copy(t, pool)

	held := startMarked(t, copyURL, testPublicURL, nil)
	held.requireStopped(t)
	lines = said(t, held.log.String(), notConfirmed)
	require.Len(t, lines, 1)
	assert.Equal(t, "database", lines[0]["changed"])
	time.Sleep(heldWait)
	assert.Positive(t, countRows(t, dbtest.SystemPool(t, copied), waiting))

	s = startMarked(t, dbURL, testPublicURL, nil)
	s.requireActs(t)
	assert.Empty(t, said(t, s.log.String(), "installation recorded"), "once")
	require.Eventually(t, func() bool { return countRows(t, dbtest.SystemPool(t, pool), waiting) == 0 }, 15*time.Second, 100*time.Millisecond)
}

// TestReplicasOnEmptyMarks: two replicas that start at once record the installation once
// and both act. A third one under another address is held alone.
func TestReplicasOnEmptyMarks(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	markSetUp(t, sys)
	servers := make([]markedServer, 2)
	for i := range servers { // started side by side, awaited below
		servers[i] = markedServer{log: &syncBuffer{}, metrics: freeAddr(t)}
		vars := markedEnv(t, dbURL, testPublicURL)
		vars["WERBOT_METRICS_ADDR"] = servers[i].metrics
		servers[i].replica = startRunLogged(t, []string{"server"}, env(vars), Options{}, servers[i].log)
	}
	recorded := 0
	for _, s := range servers {
		s.healthy(t)
		s.requireActs(t)
		recorded += len(said(t, s.log.String(), "installation recorded"))
	}
	assert.Equal(t, 1, recorded)
	before, _ := recordedMarks(t, sys)

	other := startMarked(t, dbURL, otherPublicURL, nil)
	other.requireStopped(t)
	for _, s := range servers {
		s.requireActs(t)
	}
	after, _ := recordedMarks(t, sys)
	assert.Equal(t, before, after)
}

// TestTakenPortRecordsNothing: a start that fails for a port in use leaves the marks
// open, so the next start under another address is no other installation.
func TestTakenPortRecordsNothing(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	vars := markedEnv(t, dbURL, otherPublicURL)
	vars["WERBOT_GATEWAY_ADDR"], vars["WERBOT_INTERNAL_ADDR"] = ln.Addr().String(), freeAddr(t)
	require.ErrorIs(t, Run(t.Context(), []string{"server"}, env(vars), io.Discard), syscall.EADDRINUSE)
	bound, stopped := recordedMarks(t, sys)
	assert.Empty(t, bound+stopped)

	startMarked(t, dbURL, testPublicURL, nil).requireActs(t)
}

// The cluster number that a provider hides stops nothing: the log says it at each start.
func TestClusterUnreadableWarns(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	dbtest.ExecIn(t, pool.Config().ConnConfig.Database, "REVOKE EXECUTE ON FUNCTION pg_control_system() FROM PUBLIC")
	for range 2 {
		s := startMarked(t, dbURL, testPublicURL, nil)
		s.requireActs(t)
		lines := said(t, s.log.String(), "cannot read the PostgreSQL cluster number")
		require.Len(t, lines, 1)
		assert.Equal(t, "WARN", lines[0]["level"])
		assert.Contains(t, lines[0]["error"], "permission denied")
		s.stop()
	}
}

// Migrations record nothing: only a server that starts knows where it runs.
func TestMigrateRecordsNothing(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), []string{"migrate"}, env(markedEnv(t, dbURL, testPublicURL)), &out))
	bound, stopped := recordedMarks(t, dbtest.SystemPool(t, pool))
	assert.Empty(t, bound+stopped)
}

// A server that cannot compare the marks does not start, and nothing has run by then.
func TestLostDatabaseEndsStart(t *testing.T) {
	pool, _ := dbtest.New(t)
	lost, outage := dbtest.WithOutage(t, pool)
	cfg := config.Config{HTTPAddr: freeAddr(t), PublicURL: testPublicURL, Env: "development", WebEmbedded: true}
	withTestDefaults(t, &cfg)
	logger := slog.New(slog.DiscardHandler)
	o := testServeOpts(t, cfg, pool)
	o.Hold = newInstallation(cfg, lost, logger).hold
	outage.Lose("pg_control_system", true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := serve(ctx, cfg, logger, pool, nil, fstest.MapFS{}, o)
	require.ErrorContains(t, err, "marks of the installation")
	assert.NoError(t, ctx.Err())
	assert.False(t, riverRan(t, pool))
}

// A held server whose database is away is not confirmed by that.
func TestLostDatabaseConfirmsNothing(t *testing.T) {
	pool, _ := dbtest.New(t)
	confirmFor(t, dbtest.SystemPool(t, pool), "localhost:8080")
	lost, outage := dbtest.WithOutage(t, pool)
	i := newInstallation(config.Config{PublicURL: otherPublicURL}, lost, slog.New(slog.DiscardHandler))
	h, err := i.hold(t.Context())
	require.NoError(t, err)
	require.True(t, h.held())
	for _, at := range []string{"pg_control_system", "bound_to"} {
		outage.Lose(at, true)
		assert.False(t, i.confirmed(t.Context(), false), at)
		outage.Back()
	}
	confirmFor(t, dbtest.SystemPool(t, pool), "copy.example.test")
	assert.True(t, i.confirmed(t.Context(), false), "control")
}
