package dbx_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

func setting(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, name string) (string, error) {
	var v string
	err := q.QueryRow(ctx, "SELECT coalesce(current_setting($1, true), '')", name).Scan(&v)
	return v, err
}

func TestSystemTx(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	count := func() int {
		var n int
		require.NoError(t, sys.QueryRow(ctx, "SELECT count(*) FROM organization").Scan(&n))
		return n
	}
	insert := func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO organization (name) VALUES ('o')")
		return err
	}
	require.NoError(t, dbx.System(ctx, pool, dbx.ReasonBootstrap, func(tx pgx.Tx) error {
		v, err := setting(ctx, tx, "werbot.org_id")
		require.NoError(t, err)
		assert.Empty(t, v)
		return insert(tx)
	}))
	assert.Equal(t, 1, count())

	boom := errors.New("boom")
	err := dbx.System(ctx, pool, dbx.ReasonBootstrap, func(tx pgx.Tx) error {
		require.NoError(t, insert(tx))
		return boom
	})
	assert.ErrorIs(t, err, boom)
	assert.Equal(t, 1, count())
}

func TestInOrgSetsContext(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	org, user := uuid.New(), uuid.New()
	require.NoError(t, dbx.InOrg(ctx, pool, org, user, func(tx pgx.Tx) error {
		o, err := setting(ctx, tx, "werbot.org_id")
		require.NoError(t, err)
		u, err := setting(ctx, tx, "werbot.user_id")
		require.NoError(t, err)
		assert.Equal(t, org.String(), o)
		assert.Equal(t, user.String(), u)
		return nil
	}))
	// transaction-local: nothing leaks to the next user of the connection
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	o, err := setting(ctx, conn, "werbot.org_id")
	require.NoError(t, err)
	assert.Empty(t, o)

	called := false
	err = dbx.InOrg(ctx, pool, uuid.Nil, user, func(pgx.Tx) error { called = true; return nil })
	assert.ErrorIs(t, err, dbx.ErrNoOrg)
	assert.False(t, called)
}

func TestSystemRequiresReason(t *testing.T) {
	pool, _ := dbtest.New(t)
	called := false
	err := dbx.System(context.Background(), pool, "", func(pgx.Tx) error { called = true; return nil })
	assert.ErrorContains(t, err, "dbx: system reason required")
	assert.False(t, called)
}

func TestTxPoolExhaustedIsUnavailable(t *testing.T) {
	_, url := dbtest.New(t)
	ctx := context.Background()
	pool, err := db.Open(ctx, url+"&pool_max_conns=1")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	c, err := pool.Acquire(ctx)
	require.NoError(t, err)
	t.Cleanup(c.Release)

	ctx2, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = dbx.System(ctx2, pool, dbx.ReasonBootstrap, func(pgx.Tx) error { return nil })
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)))
	assert.Less(t, time.Since(start), time.Second)
}

// TestPoolDoesNotLeakOrgContext runs the helpers one after another on the one
// connection of a db.Open pool: each transaction gets its own role and
// context, and a plain query after any of them — failed and panicking ones
// included — runs as werbot_app without context.
func TestPoolDoesNotLeakOrgContext(t *testing.T) {
	_, url := dbtest.New(t)
	ctx := context.Background()
	pool, err := db.Open(ctx, url+"&pool_max_conns=1")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	a, b, user := uuid.New(), uuid.New(), uuid.New()
	var pid uint32
	plain := func(after string) {
		t.Helper()
		conn, err := pool.Acquire(ctx)
		require.NoError(t, err)
		defer conn.Release()
		if pid == 0 {
			pid = conn.Conn().PgConn().PID()
		}
		require.Equal(t, pid, conn.Conn().PgConn().PID(), "one connection throughout")
		assert.Equal(t, txState{"werbot_app", "", ""}, state(t, conn), "after %s", after)
	}
	in := func(org uuid.UUID) (got txState) {
		require.NoError(t, dbx.InOrg(ctx, pool, org, user, func(tx pgx.Tx) error { got = state(t, tx); return nil }))
		return got
	}

	assert.Equal(t, txState{"werbot_app", a.String(), user.String()}, in(a))
	var sys txState
	require.NoError(t, dbx.System(ctx, pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error { sys = state(t, tx); return nil }))
	assert.Equal(t, txState{"werbot_system", "", ""}, sys)
	assert.Equal(t, txState{"werbot_app", b.String(), user.String()}, in(b), "InOrg(B) sees only B's context")
	plain("InOrg, System, InOrg")

	boom := errors.New("boom")
	assert.ErrorIs(t, dbx.System(ctx, pool, dbx.ReasonMaintenance, func(pgx.Tx) error { return boom }), boom)
	plain("a failed System")
	assert.Panics(t, func() {
		_ = dbx.System(ctx, pool, dbx.ReasonMaintenance, func(pgx.Tx) error { panic(boom) })
	})
	plain("a panicking System")

	var n int
	assert.Error(t, dbx.SystemAsync(pool, dbx.ReasonMaintenance, func(r *dbx.Read) error {
		return r.QueryRow(ctx, "SELECT 1 / 0").Scan(&n)
	}))
	plain("a failed SystemAsync")
	assert.Panics(t, func() {
		_ = dbx.SystemAsync(pool, dbx.ReasonMaintenance, func(r *dbx.Read) error {
			r.QueryRow(ctx, "SELECT 1") // the batch is open when fn panics
			panic(boom)
		})
	})
	plain("a panicking SystemAsync")

	assert.ErrorIs(t, dbx.InOrg(ctx, pool, a, user, func(pgx.Tx) error { return boom }), boom)
	plain("a failed InOrg")
	assert.Panics(t, func() {
		_ = dbx.InOrg(ctx, pool, a, user, func(pgx.Tx) error { panic(boom) })
	})
	plain("a panicking InOrg")
	assert.Error(t, dbx.ReadInOrg(pool, a, user, func(r *dbx.Read) error {
		return r.QueryRow(ctx, "SELECT 1 / 0").Scan(&n)
	}))
	plain("a failed ReadInOrg")
	assert.Error(t, dbx.WriteInOrgAsync(pool, a, user, func(r *dbx.Read) error {
		return r.QueryRow(ctx, "SELECT 1 / 0").Scan(&n)
	}))
	plain("a failed WriteInOrgAsync")
	require.NoError(t, dbx.ReadInOrg(pool, b, user, func(r *dbx.Read) error { return r.QueryRow(ctx, "SELECT 1").Scan(&n) }))
	plain("a ReadInOrg")
	require.NoError(t, dbx.WriteInOrgAsync(pool, b, user, func(r *dbx.Read) error { return r.QueryRow(ctx, "SELECT 1").Scan(&n) }))
	plain("a WriteInOrgAsync")
	assert.Equal(t, txState{"werbot_app", a.String(), user.String()}, in(a))
	plain("InOrg after the failures")
}
