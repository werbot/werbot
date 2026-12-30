package audit_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// waitLock waits until a statement of this database LIKE query waits for a lock.
// It reads pg_stat_activity as the login (dbtest.LoginPool).
func (e retEnv) waitLock(t *testing.T, query, msg string) {
	t.Helper()
	login := dbtest.LoginPool(t, e.pool)
	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, login.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			 AND query LIKE $1 AND wait_event_type = 'Lock'`, query).Scan(&n))
		return n > 0
	}, 10*time.Second, 20*time.Millisecond, msg)
}

// waitDetach waits until a DETACH of this database waits for the
// transactions that use the parent.
func (e retEnv) waitDetach(t *testing.T) {
	t.Helper()
	e.waitLock(t, "ALTER TABLE % DETACH PARTITION %", "retention must wait in a DETACH, never in a DROP of an attached partition")
}

// writeNow writes an audit event of org and fails when it waits a second.
func (e retEnv) writeNow(t *testing.T, org uuid.UUID) { e.writeWithin(t, org, time.Second) }

// writeWithin writes an audit event of org and fails when it waits d.
func (e retEnv) writeWithin(t *testing.T, org uuid.UUID, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	require.NoError(t, dbx.InOrg(ctx, e.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &org, ActorKind: "system", Action: "test.write"})
	}), "an audit write must not wait for retention")
}

// holdParent opens a transaction that reads audit_event (ACCESS SHARE until it ends).
func (e retEnv) holdParent(t *testing.T) pgx.Tx {
	t.Helper()
	return e.hold(t, "SELECT 1 FROM audit_event LIMIT 1")
}

// hold opens a transaction that runs sql and keeps its locks until it ends.
func (e retEnv) hold(t *testing.T, sql string, args ...any) pgx.Tx {
	t.Helper()
	tx, err := e.sys.Begin(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
	return tx
}

func (e retEnv) runAsync(t *testing.T) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- audit.NewRetention(e.pool, 720*time.Hour, nil, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Run(context.Background(), time.Now())
	}()
	return done
}

func wait(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("retention did not finish")
	}
}

// TestRetentionDoesNotBlockWrites (Ruling C12): while an export transaction
// holds ACCESS SHARE on audit_event, retention waits in DETACH … CONCURRENTLY
// and audit writes go on; once the reader ends, the partition is dropped.
func TestRetentionDoesNotBlockWrites(t *testing.T) {
	e := newRetEnv(t)
	a := dbtest.Org(t, e.pool)
	e.auditAt(t, a, "member.invite", jan10)
	reader := e.holdParent(t)
	done := e.runAsync(t)
	e.waitDetach(t)
	e.writeNow(t, a)

	require.NoError(t, reader.Rollback(t.Context()))
	wait(t, done)
	assert.False(t, e.exists(t, "audit_event_202001"))
}

// TestRetentionGapUpperBound (Ruling G6): cursors are read before the detach,
// so a delivery that moves a cursor during it cannot hide undelivered events.
func TestRetentionGapUpperBound(t *testing.T) {
	e := newRetEnv(t)
	a := dbtest.Org(t, e.pool)
	s := e.sink(t, a, "s", true, "audit")
	e.auditAt(t, a, "member.invite", jan10)
	e.auditAt(t, a, "member.remove", jan20)
	reader := e.holdParent(t)
	done := e.runAsync(t)
	e.waitDetach(t)
	e.deliverAll(t, s)
	require.NoError(t, reader.Rollback(t.Context()))
	wait(t, done)
	assert.Equal(t, int64(2), e.gaps(t, a)[key(s, "audit")].Count, "counted from the cursor read before the detach")
}

// TestRetentionResumesDetach (Ruling G6): an interrupted DETACH … CONCURRENTLY
// (detach pending) and a detached table that was never dropped are finished
// by the next run, gaps included.
func TestRetentionResumesDetach(t *testing.T) {
	e := newRetEnv(t)
	a := dbtest.Org(t, e.pool)
	s := e.sink(t, a, "s", true, "audit", "queries")
	e.auditAt(t, a, "member.invite", jan10)
	e.queryAt(t, a, "query", jan10)

	reader := e.holdParent(t)
	// The server ends the wait (lock_timeout), as Retention.detach does: a
	// client-side cancel reaches the server asynchronously, after the reader
	// may have ended and let the detach finish.
	cfg := e.pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["lock_timeout"] = "500ms"
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	_, err = conn.Exec(t.Context(), "SET ROLE werbot_owner")
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), "ALTER TABLE audit_event DETACH PARTITION audit_event_202001 CONCURRENTLY")
	pe, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the detach waits for the reader and times out: %v", err)
	require.Equal(t, "55P03", pe.Code)
	require.NoError(t, reader.Rollback(t.Context()))
	var pending bool
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"SELECT inhdetachpending FROM pg_inherits WHERE inhrelid = 'audit_event_202001'::regclass").Scan(&pending))
	require.True(t, pending)
	_, err = e.owner.Exec(t.Context(), "ALTER TABLE query_event DETACH PARTITION query_event_202001")
	require.NoError(t, err)

	// FINALIZE, unlike a DROP of the pending partition, lets writers go on.
	reader = e.holdParent(t)
	done := e.runAsync(t)
	e.waitDetach(t)
	e.writeNow(t, a)
	require.NoError(t, reader.Rollback(t.Context()))
	wait(t, done)
	assert.False(t, e.exists(t, "audit_event_202001"))
	assert.False(t, e.exists(t, "query_event_202001"))
	gaps := e.gaps(t, a)
	assert.Equal(t, int64(1), gaps[key(s, "audit")].Count)
	assert.Equal(t, int64(1), gaps[key(s, "queries")].Count)
}
