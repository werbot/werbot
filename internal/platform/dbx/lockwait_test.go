package dbx_test

import (
	"context"
	"strings"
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

// limits is the lock_timeout of a transaction of each kind that is opened with ctx.
func limits(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (out []string) { //nolint:revive // t first, as everywhere
	t.Helper()
	read := func(tx pgx.Tx) error {
		v, err := setting(ctx, tx, "lock_timeout")
		out = append(out, v)
		return err
	}
	require.NoError(t, dbx.InOrg(ctx, pool, uuid.New(), uuid.Nil, read))
	require.NoError(t, dbx.System(ctx, pool, dbx.ReasonLogin, read))
	return out
}

// TestWithLockWait: the limit holds for the transactions of fn, those of a derived context
// too, in the round trip of the BEGIN. Whoever kept the context has the ordinary limit once
// fn has returned, also after an error, and so has the next transaction of the connection.
func TestWithLockWait(t *testing.T) {
	pool, log := tracedPool(t)
	var kept context.Context
	require.NoError(t, dbx.WithLockWait(t.Context(), 1500*time.Millisecond, func(ctx context.Context) error {
		assert.Equal(t, []string{"1500ms", "1500ms"}, limits(t, ctx, pool))
		kept = context.WithoutCancel(ctx)
		assert.Equal(t, []string{"1500ms", "1500ms"}, limits(t, kept, pool))
		assert.Equal(t, []string{"0", "0"}, limits(t, t.Context(), pool), "beside it")
		log.reset()
		require.NoError(t, dbx.InOrg(ctx, pool, uuid.New(), uuid.Nil, func(pgx.Tx) error {
			assert.Len(t, log.reset(), 1, "one round trip")
			return nil
		}))
		return nil
	}))
	assert.Equal(t, []string{"0", "0"}, limits(t, kept, pool), "work that goes on after the call")
	require.ErrorIs(t, dbx.WithLockWait(t.Context(), time.Second, func(ctx context.Context) error { kept = ctx; return dbx.ErrNoOrg }), dbx.ErrNoOrg)
	assert.Equal(t, []string{"0", "0"}, limits(t, kept, pool))
}

// TestWithLockWaitAndConnection: of the limit and the lock_timeout of the connection the
// shorter one counts.
func TestWithLockWaitAndConnection(t *testing.T) {
	main, _ := dbtest.New(t)
	for own, want := range map[string]string{"0": "2s", "300ms": "300ms", "2s": "2s", "1min": "2s"} {
		cfg := main.Config()
		cfg.ConnConfig.RuntimeParams["lock_timeout"] = own
		pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
		require.NoError(t, err)
		require.NoError(t, dbx.WithLockWait(t.Context(), 2*time.Second, func(ctx context.Context) error {
			assert.Equal(t, []string{want, want}, limits(t, ctx, pool), own)
			return nil
		}))
		pool.Close()
	}
}

// TestWithLockWaitGivesUp: a wait for a row and for an advisory lock ends after the limit.
func TestWithLockWaitGivesUp(t *testing.T) {
	pool, _ := dbtest.New(t)
	held, err := dbtest.SystemPool(t, pool).Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(context.Background()) //nolint:errcheck // the end of the test
	org := dbtest.Org(t, pool)
	for _, sql := range []string{"SELECT FROM organization WHERE id = '" + org.String() + "' FOR UPDATE", "SELECT pg_advisory_xact_lock(46)"} {
		_, err = held.Exec(t.Context(), sql)
		require.NoError(t, err)
		begin := time.Now()
		err = dbx.WithLockWait(t.Context(), 300*time.Millisecond, func(ctx context.Context) error {
			return dbx.System(ctx, pool, dbx.ReasonLogin, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, sql); return err })
		})
		var pe *pgconn.PgError
		require.ErrorAs(t, err, &pe)
		assert.Equal(t, "55P03", pe.Code)
		assert.InDelta(t, 300, time.Since(begin).Milliseconds(), 250)
	}
}

// TestReadWithLockWait: the limit holds for the transactions of one statement too, and only
// for those of its context.
func TestReadWithLockWait(t *testing.T) {
	pool, log := tracedPool(t)
	for name, run := range map[string]func(*pgxpool.Pool, uuid.UUID, uuid.UUID, func(*dbx.Read) error) error{"read": dbx.ReadInOrg, "write": dbx.WriteInOrgAsync} {
		limit := func(ctx context.Context) (v string) {
			require.NoError(t, run(pool, uuid.New(), uuid.Nil, func(r *dbx.Read) (err error) {
				v, err = setting(ctx, r, "lock_timeout")
				return err
			}), name)
			return v
		}
		require.NoError(t, dbx.WithLockWait(t.Context(), 1500*time.Millisecond, func(ctx context.Context) error {
			log.reset()
			assert.Equal(t, "1500ms", limit(ctx), name)
			for _, sql := range log.reset() {
				assert.True(t, strings.HasPrefix(sql, "batch:"), "%s: in the one round trip of the statement", sql)
			}
			return nil
		}))
		assert.Equal(t, "0", limit(t.Context()), name)
	}
}
