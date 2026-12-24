package dbx_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestEndingSupport: from the first access that a transaction ends, its statements take
// two seconds together, although each alone is well within them, also in a savepoint.
// Without an access that goes on the transaction has no limit.
func TestEndingSupport(t *testing.T) {
	pool, _ := dbtest.New(t)
	tn := dbtest.NewTenant(t, pool, "a")
	user, request := dbtest.NewSupport(t, pool, tn)
	const nap = "SELECT pg_sleep(0.8)"
	naps := func(org, user uuid.UUID) (took time.Duration, err error) {
		err = dbx.System(t.Context(), pool, "test", func(tx pgx.Tx) error {
			ending, err := dbx.EndingSupport(t.Context(), tx, org, user)
			require.NoError(t, err)
			start := time.Now()
			defer func() { took = time.Since(start) }()
			if _, err := ending.Exec(t.Context(), nap); err != nil {
				return err
			}
			if err := pgx.BeginFunc(t.Context(), ending, func(sp pgx.Tx) error {
				_, err := sp.Exec(t.Context(), nap)
				return err
			}); err != nil {
				return err
			}
			return ending.QueryRow(t.Context(), nap).Scan(nil)
		})
		return took, err
	}
	free := func(why string) {
		took, err := naps(tn.ID, user)
		require.NoError(t, err, why)
		assert.Greater(t, took, 2300*time.Millisecond, why)
	}

	free("only asked for")
	dbtest.GrantSupport(t, pool, request)
	for _, of := range [][2]uuid.UUID{{tn.ID, user}, {uuid.Nil, user}, {tn.ID, uuid.Nil}} {
		took, err := naps(of[0], of[1])
		var pg *pgconn.PgError
		require.ErrorAs(t, err, &pg)
		assert.Equal(t, "57014", pg.Code)
		assert.Greater(t, took, 1700*time.Millisecond, "not before the limit")
	}
	dbtest.EndSupport(t, pool, request)
	free("ended")
}

// TestEndingSupportNoTimeLeft: when the time is over, a statement is refused that is too
// short for any statement_timeout, and nothing of the transaction stays.
func TestEndingSupportNoTimeLeft(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	user, request := dbtest.NewSupport(t, pool, dbtest.NewTenant(t, pool, "a"))
	dbtest.GrantSupport(t, pool, request)
	tx, err := sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // a no-op after the commit
	ending, err := dbx.EndingSupport(t.Context(), tx, uuid.Nil, user)
	require.NoError(t, err)
	_, err = ending.Exec(t.Context(), "UPDATE users SET name = 'x' WHERE id = $1", user)
	require.NoError(t, err)
	time.Sleep(2100 * time.Millisecond)
	_, err = ending.Exec(t.Context(), "SELECT")
	var pg *pgconn.PgError
	require.ErrorAs(t, err, &pg)
	assert.Equal(t, "57014", pg.Code)
	assert.Equal(t, "no time is left after the end of a support access", pg.Message)
	require.ErrorIs(t, tx.Commit(t.Context()), pgx.ErrTxCommitRollback)
	var name string
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT name FROM users WHERE id = $1", user).Scan(&name))
	assert.NotEqual(t, "x", name)
}
