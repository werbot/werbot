package app

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tenancy"
)

// TestBlockedMaintenanceJobs: while somebody holds organization B, the periodic
// jobs that write to its journal fail once and leave no retry behind, another
// job of the queue runs, and session.end_lost serves organization A. The next
// run takes what was left.
func TestBlockedMaintenanceJobs(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	count := func(sql string, args ...any) (n int) {
		t.Helper()
		require.NoError(t, sys.QueryRow(ctx, sql, args...).Scan(&n))
		return n
	}
	for _, f := range []dbtest.Fixture{a, b} {
		exec("INSERT INTO session (org_id, client_ip, started_at) VALUES ($1, '10.0.0.2', now() - interval '1 hour')", f.OrgID)
		exec(`INSERT INTO approval (org_id, kind, requester_user_id, command, status, expires_at)
			VALUES ($1, 'command', $2, 'ls', 'pending', now() - interval '1 minute')`, f.OrgID, f.MemberID)
		run := dbtest.AgentRun(t, pool, f.OrgID, dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude"), 10, 2)
		exec("UPDATE agent_run SET expires_at = now() - interval '1 second' WHERE id = $1", run)
	}

	// a statement of a job gives up after 2 s instead of 30 s
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "2000"
	slow, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(slow.Close)

	workers := river.NewWorkers()
	sessions := session.New(slow)
	session.RegisterJobs(workers, sessions, time.Now().Add(-time.Hour))
	access.RegisterApprovalJobs(workers, access.New(slow, nil, nil, access.Config{}))
	agentic.RegisterJobs(workers, agentic.New(slow, nil, agentic.Config{}))
	log := slog.New(slog.DiscardHandler)
	c, err := jobs.NewClient(pool, workers, nil, log, tenancy.Middleware(tenancy.SystemJobs, log))
	require.NoError(t, err)
	require.NoError(t, c.Start(context.Background()))
	t.Cleanup(func() { _ = c.Stop(context.Background()) })
	insert := func(args river.JobArgs) (id int64) {
		t.Helper()
		res, err := c.Insert(ctx, args, nil)
		require.NoError(t, err)
		return res.Job.ID
	}
	// state waits for the first run of the job id to end and returns how it did.
	state := func(id int64) (s string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var attempt int
			require.NoError(t, sys.QueryRow(ctx, "SELECT state::text, attempt FROM river_job WHERE id = $1", id).Scan(&s, &attempt))
			return attempt > 0 && s != "running"
		}, 30*time.Second, 20*time.Millisecond)
		return s
	}
	kinds := []river.JobArgs{session.EndLostArgs{}, access.ExpireArgs{}, agentic.ExpireArgs{}}

	tx, err := sys.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = tx.Exec(ctx, "SELECT FROM organization WHERE id = $1 FOR UPDATE", b.OrgID)
	require.NoError(t, err)

	for _, args := range kinds {
		id := insert(args)
		require.Eventually(t, func() bool {
			return count("SELECT count(*) FROM river_job WHERE id = $1 AND state = 'running'", id) == 1
		},
			10*time.Second, 5*time.Millisecond, args.Kind())
		assert.Equal(t, "completed", state(insert(session.StreamTicketGCArgs{})), "another job runs beside %s", args.Kind())
		assert.Equal(t, "discarded", state(id), "%s: one attempt", args.Kind())
	}
	open := "SELECT count(*) FROM session WHERE org_id = $1 AND ended_at IS NULL"
	assert.Zero(t, count(open, a.OrgID), "organization A is served")
	assert.Equal(t, 1, count(open, b.OrgID))
	assert.Zero(t, count("SELECT count(*) FROM audit_event WHERE org_id = $1 AND action IN ('approval.expire', 'agent.run.end')", b.OrgID))

	require.NoError(t, tx.Rollback(ctx))
	for _, args := range kinds {
		assert.Equal(t, "completed", state(insert(args)), args.Kind())
	}
	for _, f := range []dbtest.Fixture{a, b} {
		assert.Zero(t, count(open, f.OrgID))
		assert.Equal(t, 1, count("SELECT count(*) FROM approval WHERE org_id = $1 AND status = 'expired'", f.OrgID))
		assert.Equal(t, 1, count("SELECT count(*) FROM agent_run WHERE org_id = $1 AND status = 'ended'", f.OrgID))
	}
}
