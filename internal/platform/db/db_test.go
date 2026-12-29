package db_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

func withParams(t *testing.T, raw string, params map[string]string) string {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	q := u.Query()
	for k, v := range params {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func showStatementTimeout(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var v string
	require.NoError(t, pool.QueryRow(context.Background(), "SHOW statement_timeout").Scan(&v))
	return v
}

func TestMigrateIsIdempotent(t *testing.T) {
	pool, _ := dbtest.New(t) // шаблон уже мигрирован
	sqlDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = sqlDB.Close() }) // до pool.Close из dbtest: иначе Close ждёт соединения sqlDB
	require.NoError(t, db.Migrate(context.Background(), sqlDB, migrations.FS))
	var n int
	require.NoError(t, dbtest.SystemPool(t, pool).QueryRow(context.Background(), "SELECT count(*) FROM organization").Scan(&n))
	assert.Equal(t, 0, n)
}

func TestOpenUnreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := db.Open(ctx, "postgres://postgres:password@127.0.0.1:1/x?sslmode=disable")
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestOpenRuntimeParams(t *testing.T) {
	ctx := context.Background()
	_, dsn := dbtest.New(t)

	pool, err := db.Open(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	assert.Equal(t, "30s", showStatementTimeout(t, pool))

	custom, err := db.Open(ctx, withParams(t, dsn, map[string]string{"statement_timeout": "100ms", "pool_max_conns": "3"}))
	require.NoError(t, err)
	defer custom.Close()
	assert.Equal(t, "100ms", showStatementTimeout(t, custom))
	assert.Equal(t, int32(3), custom.Config().MaxConns)

	_, err = custom.Exec(ctx, "SELECT pg_sleep(1)")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "57014", pgErr.Code)
}

// JIT compile time exceeds the run time of the app's OLTP queries, so Open
// turns it off unless the URL sets it.
func TestOpenJITOff(t *testing.T) {
	ctx := context.Background()
	_, dsn := dbtest.New(t)
	show := func(pool *pgxpool.Pool) string {
		var v string
		require.NoError(t, pool.QueryRow(ctx, "SHOW jit").Scan(&v))
		return v
	}

	pool, err := db.Open(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	assert.Equal(t, "off", show(pool))

	custom, err := db.Open(ctx, withParams(t, dsn, map[string]string{"jit": "on"}))
	require.NoError(t, err)
	defer custom.Close()
	assert.Equal(t, "on", show(custom))
}

func TestOpenBootstrap(t *testing.T) {
	ctx := context.Background()
	_, dsn := dbtest.New(t)

	pool, err := db.OpenBootstrap(ctx, withParams(t, dsn, map[string]string{"statement_timeout": "100ms", "pool_max_conns": "10"}))
	require.NoError(t, err)
	defer pool.Close()
	assert.Equal(t, "0", showStatementTimeout(t, pool))
	assert.Equal(t, int32(2), pool.Config().MaxConns)
	_, err = pool.Exec(ctx, "SELECT pg_sleep(0.3)")
	assert.NoError(t, err)
}

func TestWithLockSerializes(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()

	var active, maxActive atomic.Int32
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			errs[i] = db.WithLock(ctx, pool, db.BootstrapLock, func(context.Context) error {
				n := active.Add(1)
				for {
					m := maxActive.Load()
					if n <= m || maxActive.CompareAndSwap(m, n) {
						break
					}
				}
				time.Sleep(50 * time.Millisecond)
				active.Add(-1)
				return nil
			})
		})
	}
	wg.Wait()
	for _, err := range errs {
		assert.NoError(t, err)
	}
	assert.Equal(t, int32(1), maxActive.Load())
}

func TestWithLockReleases(t *testing.T) {
	pool, dsn := dbtest.New(t)
	errBoom := errors.New("boom")

	// Advisory locks are reentrant within a session and the pool reuses the
	// same idle connection, so release is checked from a separate session.
	other, err := db.Open(context.Background(), dsn)
	require.NoError(t, err)
	defer other.Close()
	assertReleased := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, err := other.Acquire(ctx)
		require.NoError(t, err)
		defer conn.Release()
		var locked, unlocked bool
		require.NoError(t, conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", db.BootstrapLock).Scan(&locked))
		require.True(t, locked, "lock still held by another session")
		require.NoError(t, conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", db.BootstrapLock).Scan(&unlocked))
		require.True(t, unlocked)
	}
	// A failed unlock closes the session, which also frees the lock, but only
	// asynchronously; the unlock must succeed on the same session instead.
	backendPID := func() int32 {
		t.Helper()
		var pid int32
		require.NoError(t, pool.QueryRow(context.Background(), "SELECT pg_backend_pid()").Scan(&pid))
		return pid
	}
	pid := backendPID()

	err = db.WithLock(context.Background(), pool, db.BootstrapLock, func(context.Context) error { return errBoom })
	assert.ErrorIs(t, err, errBoom)
	assertReleased()
	assert.Equal(t, pid, backendPID(), "connection was dropped instead of unlocked")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = db.WithLock(ctx, pool, db.BootstrapLock, func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	})
	assert.Error(t, err)
	assertReleased()
	assert.Equal(t, pid, backendPID(), "connection was dropped instead of unlocked")
}

func TestWithLockWaitHonorsContext(t *testing.T) {
	pool, _ := dbtest.New(t)

	held := make(chan struct{})
	release := make(chan struct{})
	firstErr := make(chan error, 1)
	go func() {
		firstErr <- db.WithLock(context.Background(), pool, db.BootstrapLock, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	called := false
	start := time.Now()
	err := db.WithLock(ctx, pool, db.BootstrapLock, func(context.Context) error {
		called = true
		return nil
	})
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.False(t, called)

	close(release)
	assert.NoError(t, <-firstErr)
}

// A migration whose version is lower than the applied maximum (another
// branch merged later) still applies instead of failing the whole run.
func TestMigrateAllowsMissing(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := sql.Open("pgx", dbtest.Empty(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	mig := func(table string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE " + table + " (a int);\n-- +goose Down\nDROP TABLE " + table + ";\n")}
	}
	fsys := fstest.MapFS{"00001_a.sql": mig("mig_a"), "01000_c.sql": mig("mig_c")}
	require.NoError(t, db.Migrate(ctx, sqlDB, fsys))

	fsys["00500_b.sql"] = mig("mig_b")
	require.NoError(t, db.Migrate(ctx, sqlDB, fsys))
	for _, table := range []string{"mig_a", "mig_b", "mig_c"} {
		var found bool
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&found))
		assert.True(t, found, table)
	}
}

// TestPending: the versions without a row, ascending, also below the applied
// maximum; a look creates no version table.
func TestPending(t *testing.T) {
	pool, url := dbtest.New(t)
	ctx := t.Context()
	look, err := db.OpenReadOnly(ctx, url)
	require.NoError(t, err)
	t.Cleanup(look.Close)
	file := func(table string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE " + table + " (id int);\n")}
	}
	fsys := fstest.MapFS{"00002_b.sql": file("pending_b")}
	got, err := db.Pending(ctx, look, fsys, "goose_pending")
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, got)
	var exists bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT to_regclass('goose_pending') IS NOT NULL").Scan(&exists))
	assert.False(t, exists)

	sqlDB := stdlib.OpenDBFromPool(dbtest.OwnerPool(t, pool))
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.MigrateTable(ctx, sqlDB, fsys, "goose_pending"))
	got, err = db.Pending(ctx, look, fsys, "goose_pending")
	require.NoError(t, err)
	assert.Empty(t, got)
	fsys["00001_a.sql"], fsys["00003_c.sql"] = file("pending_a"), file("pending_c")
	got, err = db.Pending(ctx, look, fsys, "goose_pending")
	require.NoError(t, err)
	assert.Equal(t, []int64{1, 3}, got)
}

// TestOpenReadOnly: PostgreSQL refuses a write that OpenBootstrap may do.
func TestOpenReadOnly(t *testing.T) {
	_, url := dbtest.New(t)
	ctx := t.Context()
	boot, err := db.OpenBootstrap(ctx, url)
	require.NoError(t, err)
	t.Cleanup(boot.Close)
	_, err = boot.Exec(ctx, "CREATE TABLE written (id int)")
	require.NoError(t, err)
	look, err := db.OpenReadOnly(ctx, url)
	require.NoError(t, err)
	t.Cleanup(look.Close)
	_, err = look.Exec(ctx, "DROP TABLE written")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "25006", pgErr.Code)
}
