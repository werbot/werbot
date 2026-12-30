package dbx_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// timeoutPool is a pool of one connection whose own statement_timeout is own.
func timeoutPool(t *testing.T, own string) (*pgxpool.Pool, *sqlLog) {
	t.Helper()
	main, log := tracedPool(t)
	cfg := main.Config()
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = own
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, log
}

// inOrgTimeout is the statement_timeout of a transaction of InOrg with ctx.
func inOrgTimeout(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (v string) { //nolint:revive // t first, as everywhere
	t.Helper()
	require.NoError(t, dbx.InOrg(ctx, pool, uuid.New(), uuid.Nil, func(tx pgx.Tx) (err error) {
		v, err = setting(ctx, tx, "statement_timeout")
		return err
	}))
	return v
}

// TestWithStatementTimeout: of the time in ctx and that of the connection the shorter one counts,
// 0 is none.
func TestWithStatementTimeout(t *testing.T) {
	for _, c := range []struct {
		own  string
		d    time.Duration
		want string
	}{
		{"30s", 10 * time.Second, "10s"}, {"30s", 1500 * time.Millisecond, "1500ms"}, {"3s", 10 * time.Second, "3s"}, {"10s", 10 * time.Second, "10s"},
		{"0", 10 * time.Second, "10s"}, {"30s", 0, "30s"}, {"30s", -time.Second, "30s"}, {"30s", time.Microsecond, "1ms"},
	} {
		pool, _ := timeoutPool(t, c.own)
		if c.want == "1ms" { // too short to ask for it
			err := dbx.InOrg(dbx.WithStatementTimeout(t.Context(), c.d), pool, uuid.New(), uuid.Nil, func(tx pgx.Tx) error {
				_, err := tx.Exec(t.Context(), "SELECT pg_sleep(1)")
				return err
			})
			assertCut(t, err)
			continue
		}
		assert.Equal(t, c.want, inOrgTimeout(t, dbx.WithStatementTimeout(t.Context(), c.d), pool), "%s, %s", c.own, c.d)
	}
}

func assertCut(t *testing.T, err error) {
	t.Helper()
	var pe *pgconn.PgError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, "57014", pe.Code)
}

// TestWithStatementTimeoutOnlyInOrg: it ends a slow statement, in the round trip of the BEGIN of
// InOrg. The next transaction of the connection, one without the context and those of the other
// kinds have the ordinary time.
func TestWithStatementTimeoutOnlyInOrg(t *testing.T) {
	pool, log := timeoutPool(t, "30s")
	ctx := dbx.WithStatementTimeout(t.Context(), 200*time.Millisecond)
	log.reset()
	assertCut(t, dbx.InOrg(ctx, pool, uuid.New(), uuid.Nil, func(tx pgx.Tx) error {
		assert.Len(t, log.reset(), 1, "one round trip")
		_, err := tx.Exec(ctx, "SELECT pg_sleep(5)")
		return err
	}))
	assert.Equal(t, "200ms", inOrgTimeout(t, ctx, pool), "control: this one commits")
	assert.Equal(t, "30s", inOrgTimeout(t, t.Context(), pool))

	read := func(q interface {
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	}) error {
		var v string
		err := q.QueryRow(ctx, "SELECT current_setting('statement_timeout')").Scan(&v)
		assert.Equal(t, "30s", v)
		return err
	}
	inTx := func(tx pgx.Tx) error { return read(tx) }
	require.NoError(t, dbx.System(ctx, pool, dbx.ReasonLogin, inTx))
	require.NoError(t, dbx.InOrgReadOnly(ctx, pool, uuid.New(), uuid.Nil, inTx))
	require.NoError(t, dbx.ReadInOrg(pool, uuid.New(), uuid.Nil, func(r *dbx.Read) error { return read(r) }))
}

// TestWithStatementTimeoutAndLockWait: a transaction can have both.
func TestWithStatementTimeoutAndLockWait(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := dbx.WithStatementTimeout(t.Context(), 10*time.Second)
	require.NoError(t, dbx.WithLockWait(ctx, 2*time.Second, func(ctx context.Context) error {
		assert.Equal(t, "10s", inOrgTimeout(t, ctx, pool))
		assert.Equal(t, "2s", limits(t, ctx, pool)[0])
		return nil
	}))
}
