package dbx_test

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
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
	assert.Equal(t, "no time is left for the transaction", pg.Message)
	require.ErrorIs(t, tx.Commit(t.Context()), pgx.ErrTxCommitRollback)
	var name string
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT name FROM users WHERE id = $1", user).Scan(&name))
	assert.NotEqual(t, "x", name)
}

// TestHolding: the first statement has the whole limit, the waits after it only waits,
// however many there are. A first statement that has used up the time leaves the rest only
// what is left. A busy machine makes each end later: the bounds leave a second for that.
func TestHolding(t *testing.T) {
	pool, _ := dbtest.New(t)
	run := func(first string, naps ...string) (took time.Duration, err error) {
		err = dbx.System(t.Context(), pool, "test", func(tx pgx.Tx) error {
			start := time.Now()
			defer func() { took = time.Since(start) }()
			tx, err := dbx.Holding(t.Context(), tx, 2*time.Second, 500*time.Millisecond, "SELECT pg_sleep($1::float8)", first)
			for _, nap := range naps {
				if err == nil {
					_, err = tx.Exec(t.Context(), "SELECT pg_sleep($1::float8)", nap)
				}
			}
			return err
		})
		return took, err
	}
	_, err := run("0.8", "0.1")
	require.NoError(t, err, "the first one is no wait")
	for name, c := range map[string]struct {
		first string
		naps  []string
		end   time.Duration
	}{
		"the first one":       {"3", nil, 2 * time.Second},
		"one wait":            {"0", []string{"3"}, 500 * time.Millisecond},
		"two waits":           {"0", []string{"0.3", "0.3"}, 500 * time.Millisecond},
		"what the first left": {"1.8", []string{"0.4"}, 2 * time.Second},
	} {
		took, err := run(c.first, c.naps...)
		require.True(t, apperr.IsBusy(err), "%s: %v", name, err)
		assert.Greater(t, took, c.end-50*time.Millisecond, name)
		assert.Less(t, took, c.end+time.Second, name)
	}
}

// napTx is a transaction in which each statement takes a round trip and as long as its
// argument says.
type napTx struct {
	pgx.Tx
	limits []string // of each statement without an argument: it sets one
}

// napTrip is the round trip of a napTx.
const napTrip = 60 * time.Millisecond

func (n *napTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	time.Sleep(napTrip)
	if len(args) == 0 {
		n.limits = append(n.limits, strings.TrimPrefix(sql, "SET LOCAL statement_timeout = "))
		return pgconn.CommandTag{}, nil
	}
	time.Sleep(args[0].(time.Duration))
	return pgconn.CommandTag{}, nil
}

func (n *napTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	for _, q := range b.QueuedQueries {
		_, _ = n.Exec(ctx, q.SQL, q.Arguments...)
	}
	return doneBatch{}
}

type doneBatch struct{ pgx.BatchResults }

func (doneBatch) Close() error { return nil }

// TestHoldingCounts: a statement that waits for nobody costs nothing of the waits, however
// many there are, nor does the first one or a round trip; a wait costs what it took. All
// together end with the limit. The clock is not real, as on a busy machine a short statement
// can take as long as a wait.
func TestHoldingCounts(t *testing.T) {
	const ms = time.Millisecond
	for name, c := range map[string]struct {
		limit, first time.Duration
		naps         []time.Duration
		limits       []string
	}{
		"waits":               {time.Minute, time.Second, append(slices.Repeat([]time.Duration{49 * ms}, 40), 50*ms, 200*ms, 240*ms, 0, 0), []string{"60000", "500", "450", "250", "10"}},
		"what the first left": {2 * time.Second, 1500 * ms, []time.Duration{0}, []string{"2000", "500", "320"}}, // three round trips
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := &napTx{}
				tx, err := dbx.Holding(t.Context(), db, c.limit, 500*ms, "lock", c.first)
				for _, nap := range c.naps {
					require.NoError(t, err)
					_, err = tx.Exec(t.Context(), "nap", nap)
				}
				require.NoError(t, err)
				require.Equal(t, c.limits, db.limits)
			})
		})
	}
}

// farConn is a connection to a database that is d away.
type farConn struct {
	net.Conn
	d time.Duration
}

func (c farConn) Write(b []byte) (int, error) { time.Sleep(c.d); return c.Conn.Write(b) }

// TestHoldingFar: the way to a database far away is no wait for others, a wait there still is one.
func TestHoldingFar(t *testing.T) {
	near, _ := dbtest.New(t)
	cfg := near.Config()
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := new(net.Dialer).DialContext(ctx, network, addr)
		return farConn{c, 60 * time.Millisecond}, err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	run := func(naps ...string) error {
		return dbx.System(t.Context(), pool, "test", func(tx pgx.Tx) error {
			tx, err := dbx.Holding(t.Context(), tx, 2*time.Second, 500*time.Millisecond, "SELECT 1")
			for _, nap := range naps {
				if err == nil {
					_, err = tx.Exec(t.Context(), "SELECT pg_sleep($1::float8)", nap)
				}
			}
			return err
		})
	}
	require.NoError(t, run(slices.Repeat([]string{"0"}, 12)...))
	require.True(t, apperr.IsBusy(run("0.4", "0.4")))
}
