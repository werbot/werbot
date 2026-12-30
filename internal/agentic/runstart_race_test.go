package agentic_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// A token exchange that starts a run while a revoke of its subject session
// is in flight (the session revoked and its runs ended, not yet committed)
// waits for the revoke and then refuses: no run stays running on a revoked
// session. The revoke runs in the member's organization transaction, as
// RevokeCLISession does.
func TestStartRunWaitsForSubjectRevoke(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	a, err := svc.EnsureAgent(bg, f.OrgID, f.MemberID, "claude")
	require.NoError(t, err)
	session := f.MCPSession(t, pool, f.MemberID, a.ID)

	done := make(chan error, 1)
	require.NoError(t, dbx.InOrg(bg, pool, f.OrgID, f.MemberID, func(revoke pgx.Tx) error {
		_, err := revoke.Exec(bg, "UPDATE cli_session SET revoked_at = now() WHERE id = $1", session)
		require.NoError(t, err)
		require.NoError(t, svc.EndSessionRuns(bg, revoke, []uuid.UUID{session}, "revoked"))
		go func() {
			_, err := svc.StartRun(bg, a, "werbot-agent", "", &session)
			done <- err
		}()
		waitStart(t, pool, done, "the exchange ends or waits on a row lock")
		return nil
	}))

	assert.ErrorIs(t, <-done, apperr.ErrUnauthenticated, "the exchange sees the revoked session")
	assert.Zero(t, running(t, sys, session), "no run stays running on a revoked session")
}

// A freeze in flight (the agent locked FOR UPDATE, then its sessions
// revoked) while a token exchange starts a run of the agent: the exchange
// waits on the agent before it locks the session, the freeze's order, so
// the freeze revokes without a deadlock and the exchange sees the agent
// frozen.
func TestStartRunWaitsForAgentFreeze(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	a, err := svc.EnsureAgent(bg, f.OrgID, f.MemberID, "claude")
	require.NoError(t, err)
	session := f.MCPSession(t, pool, f.MemberID, a.ID)
	err = freezeDuring(t, svc, pool, f.OrgID, a.ID, session, func() error {
		_, err := svc.StartRun(bg, a, "werbot-agent", "", &session)
		return err
	})
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "the exchange sees the agent frozen")
	assert.Zero(t, running(t, sys, session), "no run stays running on a revoked session")
}

// The same freeze while an MCP client's first call opens the run of its
// session (RunForSession): it waits on the agent before it locks the
// session, so the freeze revokes without a deadlock and the call finds the
// session revoked.
func TestRunForSessionWaitsForAgentFreeze(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent, session := mcpSession(t, pool, f)
	err := freezeDuring(t, svc, pool, f.OrgID, agent, session, func() error {
		_, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
		return err
	})
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated, "the call sees the session revoked")
	assert.Zero(t, running(t, sys, session), "no run stays running on a revoked session")
}

// freezeDuring runs start while a freeze of agent is in flight in the
// organization's transaction, as FreezeAgentTx runs in its caller's: the
// agent locked FOR UPDATE first, then session revoked, its runs ended and
// the agent frozen, as FreezeAgentTx orders them. The freeze must not
// deadlock; it returns start's error.
func freezeDuring(t *testing.T, svc *agentic.Service, pool *pgxpool.Pool, org, agent, session uuid.UUID, start func() error) error {
	t.Helper()
	done := make(chan error, 1)
	require.NoError(t, dbx.InOrg(bg, pool, org, uuid.Nil, func(freeze pgx.Tx) error {
		_, err := freeze.Exec(bg, "SELECT 1 FROM agent WHERE id = $1 FOR UPDATE", agent)
		require.NoError(t, err)
		go func() { done <- start() }()
		waitStart(t, pool, done, "the start ends or waits on a row lock")
		_, err = freeze.Exec(bg, "UPDATE cli_session SET revoked_at = now() WHERE id = $1", session)
		require.NoError(t, err, "the freeze revokes the session without a deadlock")
		require.NoError(t, svc.EndSessionRuns(bg, freeze, []uuid.UUID{session}, "agent_frozen"))
		_, err = freeze.Exec(bg, "UPDATE agent SET status = 'frozen' WHERE id = $1", agent)
		return err
	}))
	return <-done
}

// waitStart waits until the start ends (done) or waits on a row lock.
func waitStart(t *testing.T, pool *pgxpool.Pool, done chan error, msg string) {
	t.Helper()
	login := dbtest.LoginPool(t, pool)
	require.Eventually(t, func() bool { return len(done) > 0 || lockWaits(t, login) > 0 }, 10*time.Second, 10*time.Millisecond, msg)
}

// running counts the running runs opened by session.
func running(t *testing.T, sys *pgxpool.Pool, session uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, sys.QueryRow(bg, "SELECT count(*) FROM agent_run WHERE cli_session_id = $1 AND status = 'running'",
		session).Scan(&n))
	return n
}

// lockWaits counts the backends of the test database waiting on a lock; pool
// is a dbtest.LoginPool, which sees the wait events of the app connections.
func lockWaits(t *testing.T, pool *pgxpool.Pool) (n int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(bg, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
	return n
}
