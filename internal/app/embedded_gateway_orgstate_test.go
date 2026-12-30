package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// setOrgState puts organization org in state.
func setOrgState(t *testing.T, sys *pgxpool.Pool, org uuid.UUID, state string) {
	t.Helper()
	_, err := sys.Exec(t.Context(), "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1", org, state)
	require.NoError(t, err)
}

// enrolledIn is the organization of instance id, uuid.Nil without such a row.
func enrolledIn(t *testing.T, sys *pgxpool.Pool, id uuid.UUID) (org uuid.UUID) {
	t.Helper()
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT coalesce((SELECT org_id FROM gateway_instance WHERE id = $1), $2)", id, uuid.Nil).Scan(&org))
	return org
}

// instanceIn is the instance of the identity in dir.
func instanceIn(dir string) uuid.UUID {
	id, _ := gateway.StoredIdentity(dir)
	return id
}

// fastEmbedded shortens the waits of the embedded gateway until the test ends.
func fastEmbedded(t *testing.T) {
	t.Helper()
	poll, check := orgPollInterval, orgCheckInterval
	orgPollInterval, orgCheckInterval = 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { orgPollInterval, orgCheckInterval = poll, check })
}

// runEmbedded runs the embedded gateway until the returned stop, which also waits for it.
func runEmbedded(t *testing.T, run func(ctx context.Context) error) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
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
		case <-time.After(15 * time.Second):
			t.Error("embedded gateway did not return within 15s")
		}
	}
	t.Cleanup(stop)
	return stop
}

// TestEmbeddedGatewayForgetsPurgedOrg: an embedded gateway whose
// organization was purged forgets its identity and enrolls in the oldest
// active organization, while it runs and when it starts. A suspension leaves the
// identity alone.
func TestEmbeddedGatewayForgetsPurgedOrg(t *testing.T) {
	fastEmbedded(t)
	pool, cfg, gws := embeddedSetup(t)
	sys := dbtest.SystemPool(t, pool)
	var first uuid.UUID
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT id FROM organization").Scan(&first))
	stopped, second, third := dbtest.Org(t, pool), dbtest.Org(t, pool), dbtest.Org(t, pool)
	setOrgState(t, sys, stopped, "suspended")
	startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	dir := filepath.Join(cfg.DataDir, "gateway")
	run := func(ctx context.Context) error {
		return runEmbeddedGateway(ctx, cfg, env(map[string]string{"WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0"}), nil, pool, nil, gws,
			metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	}
	joins := func(org uuid.UUID) uuid.UUID {
		t.Helper()
		require.Eventually(t, func() bool { return enrolledIn(t, sys, instanceIn(dir)) == org }, 20*time.Second, 20*time.Millisecond)
		return instanceIn(dir)
	}
	purge := func(org uuid.UUID) {
		t.Helper()
		_, err := sys.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", org)
		require.NoError(t, err)
	}

	stop := runEmbedded(t, run)
	id := joins(first)
	setOrgState(t, sys, first, "suspended")
	assert.False(t, (&embeddedJoin{pool: pool, logger: slog.New(slog.DiscardHandler)}).gone(t.Context(), dir))
	assert.Equal(t, id, instanceIn(dir), "a suspended organization keeps its gateway")
	purge(first)
	joins(second)
	stop()

	purge(second)
	runEmbedded(t, run)
	joins(third)
}

// TestEmbeddedGatewayStaysOut: an embedded gateway whose instance somebody deleted
// keeps its identity while its organization lives, in any state, and joins the
// oldest active organization once its own is purged.
func TestEmbeddedGatewayStaysOut(t *testing.T) {
	fastEmbedded(t)
	pool, cfg, gws := embeddedSetup(t)
	sys := dbtest.SystemPool(t, pool)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	var first uuid.UUID
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT id FROM organization").Scan(&first))
	second := dbtest.Org(t, pool)
	startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	logs := &syncBuffer{}
	run := func(ctx context.Context) error {
		return runEmbeddedGateway(ctx, cfg, env(map[string]string{"WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0"}), nil, pool, nil, gws,
			metrics.NewRegistry(), slog.New(slog.NewTextHandler(logs, nil)))
	}
	dir := filepath.Join(cfg.DataDir, "gateway")
	stop := runEmbedded(t, run)
	require.Eventually(t, func() bool { return gateway.Enrolled(dir) }, 10*time.Second, 20*time.Millisecond)
	stop()
	id, org := gateway.StoredIdentity(dir)
	require.Equal(t, first, org, "stored at the enrollment")
	require.Equal(t, first, enrolledIn(t, sys, id))

	old := runGateway
	t.Cleanup(func() { runGateway = old })
	runs := make(chan gateway.Config, 1)
	runGateway = func(ctx context.Context, c gateway.Config, _ *slog.Logger) error {
		runs <- c
		<-ctx.Done()
		return nil
	}
	nextRun := func() gateway.Config {
		t.Helper()
		select {
		case c := <-runs:
			return c
		case <-time.After(10 * time.Second):
			t.Fatal("the gateway did not run")
			return gateway.Config{}
		}
	}
	j := embeddedJoin{pool: pool, logger: slog.New(slog.NewTextHandler(logs, nil))}
	exec("DELETE FROM gateway_instance WHERE id = $1", id)
	for _, state := range []string{"active", "suspended", "pending_deletion"} {
		setOrgState(t, sys, first, state)
		assert.False(t, j.gone(t.Context(), dir), state)
	}
	setOrgState(t, sys, first, "active")
	tokens := countTokens(t, pool)
	stop = runEmbedded(t, run)
	assert.Empty(t, nextRun().JoinToken, "no enrollment")
	assert.Equal(t, id, instanceIn(dir))
	assert.Equal(t, tokens, countTokens(t, pool))
	assert.NotContains(t, logs.String(), "level=WARN")

	exec("DELETE FROM organization WHERE id = $1", first)
	next := nextRun()
	assert.Equal(t, second, next.OrgID)
	assert.NotEmpty(t, next.JoinToken)
	assert.False(t, gateway.Enrolled(dir), "the identity is forgotten")
	stop()
}

// TestEmbeddedGatewayWithoutStoredOrg: an identity from before the organization was
// stored stays when its instance is missing, and one warning says what to delete.
// While the instance exists there is none.
func TestEmbeddedGatewayWithoutStoredOrg(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	dir, logs := t.TempDir(), &syncBuffer{}
	save := func(org string) {
		t.Helper()
		identity := fmt.Sprintf(`{"gateway_id":%q,"instance_id":%q,"tunnel_url":""%s}`, f.GatewayID, f.InstanceID, org)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "gateway.json"), []byte(identity), 0o600))
	}
	j := embeddedJoin{pool: pool, logger: slog.New(slog.NewTextHandler(logs, nil))}
	save("")
	assert.False(t, j.gone(t.Context(), dir))
	assert.Empty(t, logs.String(), "its instance exists")

	_, err := sys.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", f.OrgID)
	require.NoError(t, err)
	for range 3 {
		assert.False(t, j.gone(t.Context(), dir))
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "level=WARN"), logs.String())
	assert.Contains(t, logs.String(), "delete gateway.json")
	assert.Contains(t, logs.String(), dir)

	save(fmt.Sprintf(`,"org_id":%q`, f.OrgID))
	assert.True(t, j.gone(t.Context(), dir), "control: the same with its organization")
}

// TestEmbeddedGatewayKeepsIdentity: a gateway that cannot reach the server, whose
// run fails or whose database does not answer keeps the identity of an instance
// that exists.
func TestEmbeddedGatewayKeepsIdentity(t *testing.T) {
	fastEmbedded(t)
	pool, cfg, gws := embeddedSetup(t)
	sys := dbtest.SystemPool(t, pool)
	startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	dir := filepath.Join(cfg.DataDir, "gateway")
	run := func(p *pgxpool.Pool) func(ctx context.Context) error {
		return func(ctx context.Context) error {
			return runEmbeddedGateway(ctx, cfg, env(map[string]string{"WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0"}), nil, p, nil, gws,
				metrics.NewRegistry(), slog.New(slog.DiscardHandler))
		}
	}
	stop := runEmbedded(t, run(pool))
	require.Eventually(t, func() bool { return gateway.Enrolled(dir) }, 10*time.Second, 20*time.Millisecond)
	stop()
	id := instanceIn(dir)

	old := runGateway
	t.Cleanup(func() { runGateway = old })
	noDatabase, err := pgxpool.New(t.Context(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, err)
	t.Cleanup(noDatabase.Close)
	for name, p := range map[string]*pgxpool.Pool{"no server": pool, "no database": noDatabase} {
		ran := make(chan struct{}, 1)
		runGateway = func(ctx context.Context, c gateway.Config, _ *slog.Logger) error {
			assert.Equal(t, id, instanceIn(c.DataDir), name)
			ran <- struct{}{}
			<-ctx.Done()
			return nil
		}
		stop := runEmbedded(t, run(p))
		select {
		case <-ran:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no run with the identity", name)
		}
		assert.False(t, (&embeddedJoin{pool: p, logger: slog.New(slog.DiscardHandler)}).gone(t.Context(), dir), name)
		stop()
		assert.Empty(t, ran, "%s: one run", name)
		assert.Equal(t, id, instanceIn(dir), name)
	}
	failed := errors.New("dial tcp: connection refused")
	runGateway = func(context.Context, gateway.Config, *slog.Logger) error { return failed }
	require.ErrorIs(t, run(pool)(t.Context()), failed, "a failure after the enrollment")
	assert.Equal(t, id, instanceIn(dir))
	assert.NotEqual(t, uuid.Nil, enrolledIn(t, sys, id))
}

// TestEmbeddedGatewayLeavesSuspendedOrg: a token for an organization that is
// suspended before the enrollment is dropped, and the next one is for the oldest
// active organization.
func TestEmbeddedGatewayLeavesSuspendedOrg(t *testing.T) {
	fastEmbedded(t)
	pool, cfg, gws := embeddedSetup(t)
	sys := dbtest.SystemPool(t, pool)
	var first uuid.UUID
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT id FROM organization").Scan(&first))
	second := dbtest.Org(t, pool)
	runEmbeddedWithoutServer(t, cfg, pool, gws)
	require.Equal(t, 1, countTokens(t, pool))
	setOrgState(t, sys, first, "suspended")
	startServe(t, cfg, pool, nil, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	dir := filepath.Join(cfg.DataDir, "gateway")
	require.Eventually(t, func() bool { return enrolledIn(t, sys, instanceIn(dir)) == second }, 20*time.Second, 20*time.Millisecond)
}
