package audit_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// movedEnv is a moveEnv whose events and cursors are all above the counter.
func movedEnv(t *testing.T) moveEnv {
	t.Helper()
	e := newMoveEnv(t)
	e.deliver(t, e.pair(t))
	e.raise(t)
	e.raiseCursors(t)
	return e
}

// keepOrderBehind starts KeepOrder and returns when it waits for the locks of tx.
func (e moveEnv) keepOrderBehind(t *testing.T, tx pgx.Tx) <-chan error {
	t.Helper()
	var pid uint32
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))
	done := make(chan error, 1)
	go func() { done <- audit.KeepOrder(t.Context(), e.pool, "second") }()
	login := dbtest.LoginPool(t, e.pool)
	require.Eventually(t, func() bool {
		var waits bool
		err := login.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))", pid).Scan(&waits)
		return err == nil && waits
	}, 20*time.Second, 10*time.Millisecond)
	return done
}

// TestKeepOrderWriterWhileWaiting: events of a transaction that begins and ends while
// KeepOrder waits for the lock go out too.
func TestKeepOrderWriterWhileWaiting(t *testing.T) {
	t.Parallel()
	e := movedEnv(t)
	open, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer open.Rollback(t.Context()) //nolint:errcheck // a no-op after Commit
	_, err = open.Exec(t.Context(), "INSERT INTO audit_event (org_id, actor_kind, action) VALUES ($1, 'system', 'member.invite')", e.a.OrgID)
	require.NoError(t, err)
	done := e.keepOrderBehind(t, open)
	var during uuid.UUID
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"INSERT INTO query_event (org_id, session_id, t, kind) VALUES ($1, uuidv7(), now(), 'query') RETURNING id", e.a.OrgID).Scan(&during))
	require.NoError(t, open.Commit(t.Context()))
	require.NoError(t, <-done)
	e.runUntil(t, e.s.ID, e.r, during)
}

// TestKeepOrderBesideExport: an export that has read its sink and reads the events next is
// no deadlock.
func TestKeepOrderBesideExport(t *testing.T) {
	t.Parallel()
	e := movedEnv(t)
	run, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer run.Rollback(t.Context()) //nolint:errcheck // a no-op after Commit
	_, err = run.Exec(t.Context(), "SELECT 1 FROM audit_sink")
	require.NoError(t, err)
	done := e.keepOrderBehind(t, run)
	_, err = run.Exec(t.Context(), "SELECT 1 FROM audit_event LIMIT 1")
	require.NoError(t, err)
	require.NoError(t, run.Commit(t.Context()))
	require.NoError(t, <-done)
}

// TestKeepOrderBesideInstallationLock: a transaction that holds the installation and writes an
// event next, as every change of the license or of an instance admin, is no deadlock.
func TestKeepOrderBesideInstallationLock(t *testing.T) {
	t.Parallel()
	e := movedEnv(t)
	change, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer change.Rollback(t.Context()) //nolint:errcheck // a no-op after Commit
	_, err = change.Exec(t.Context(), "SELECT FROM installation FOR UPDATE")
	require.NoError(t, err)
	done := e.keepOrderBehind(t, change)
	time.Sleep(1500 * time.Millisecond) // over deadlock_timeout: PostgreSQL would end the change
	var id uuid.UUID
	require.NoError(t, change.QueryRow(t.Context(),
		"INSERT INTO audit_event (org_id, actor_kind, action) VALUES ($1, 'system', 'member.invite') RETURNING id", e.a.OrgID).Scan(&id))
	require.NoError(t, change.Commit(t.Context()))
	require.NoError(t, <-done)
	e.runUntil(t, e.s.ID, e.r, id)
}

// TestKeepOrderBesideRetention: a transaction that has read the events and reads the sinks
// next, as the retention of an organization, is a deadlock. PostgreSQL ends the one that looks
// for it last: KeepOrder, which tries again, or on a busy machine the other, which has changed
// nothing then. KeepOrder gets through either way.
func TestKeepOrderBesideRetention(t *testing.T) {
	t.Parallel()
	e := movedEnv(t)
	run, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer run.Rollback(t.Context()) //nolint:errcheck // a no-op after Commit
	_, err = run.Exec(t.Context(), "SELECT 1 FROM audit_event LIMIT 1")
	require.NoError(t, err)
	done := e.keepOrderBehind(t, run)
	if _, err = run.Exec(t.Context(), "SELECT 1 FROM audit_sink"); err != nil {
		var ended *pgconn.PgError
		require.ErrorAs(t, err, &ended)
		require.Equal(t, "40P01", ended.Code)
		require.NoError(t, run.Rollback(t.Context()))
	} else {
		require.NoError(t, run.Commit(t.Context()))
	}
	require.NoError(t, <-done)
}

// TestKeepOrderLargeOffset: an offset above 32 bits, which PostgreSQL writes in another form
// in a default, stays too.
func TestKeepOrderLargeOffset(t *testing.T) {
	t.Parallel()
	e := movedEnv(t)
	e.change(t, "UPDATE audit_sink SET cursor_xid = '9000000000'")
	offset := e.keepOrder(t, "second")
	require.Greater(t, offset, int64(8_000_000_000))
	assert.Equal(t, offset, e.keepOrder(t, "second"))
	assert.Equal(t, offset, e.keepOrder(t, "third"))
}

// TestKeepOrderDataOnly: the data of an installation that has moved, in the tables of a new
// one: the offset came with the data, the defaults did not.
func TestKeepOrderDataOnly(t *testing.T) {
	t.Parallel()
	e := movedEnv(t)
	require.NotZero(t, e.keepOrder(t, "second"))
	e.deliver(t, e.pair(t))
	_, err := dbtest.LoginPool(t, e.pool).Exec(t.Context(), `SET ROLE werbot_owner;
		ALTER TABLE audit_event ALTER xid SET DEFAULT pg_current_xact_id();
		ALTER TABLE query_event ALTER xid SET DEFAULT pg_current_xact_id();
		RESET ROLE`)
	require.NoError(t, err)
	early := e.pair(t)
	require.NotZero(t, e.keepOrder(t, "third"))
	next := e.pair(t)
	e.deliver(t, next)
	assert.Equal(t, each(early, next), e.got(early, next))
}

// TestKeepOrderDataOnlySameCluster: the same in another database of the cluster and without a
// sink: one that is created later gets the new events and none of the old ones.
func TestKeepOrderDataOnlySameCluster(t *testing.T) {
	t.Parallel()
	e := newMoveEnv(t)
	require.Zero(t, e.keepOrder(t, "same"))
	old := e.pair(t)
	e.raise(t)
	e.change(t, "DELETE FROM audit_sink")
	e.change(t, "UPDATE installation SET xid_offset = $1", moved)
	require.Greater(t, e.keepOrder(t, "same"), int64(moved/2))
	in := webhook("later", e.r.srv.URL)
	in.Categories = e.s.Categories
	e.s, _ = e.create(t, in, "")
	next := e.pair(t)
	e.deliver(t, next)
	assert.Equal(t, each(next), e.got(old, next))
}
