package dbx_test

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// txState is what a transaction runs as: its role and context.
type txState struct{ role, org, user string }

const stateSQL = "SELECT current_user::text, coalesce(current_setting('werbot.org_id', true), ''), coalesce(current_setting('werbot.user_id', true), '')"

func state(t *testing.T, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) txState {
	t.Helper()
	var s txState
	require.NoError(t, q.QueryRow(context.Background(), stateSQL).Scan(&s.role, &s.org, &s.user))
	return s
}

// orgCount counts the organizations named name as werbot_system.
func orgCount(t *testing.T, pool *pgxpool.Pool, name string) (n int) {
	t.Helper()
	require.NoError(t, dbx.System(context.Background(), pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), "SELECT count(*) FROM organization WHERE name = $1", name).Scan(&n)
	}))
	return n
}

func TestInOrgSetsRoleAndContext(t *testing.T) {
	pool, _ := tracedPool(t)
	ctx := context.Background()
	org, user := uuid.New(), uuid.New()
	var got txState
	require.NoError(t, dbx.InOrg(ctx, pool, org, user, func(tx pgx.Tx) error { got = state(t, tx); return nil }))
	assert.Equal(t, txState{"werbot_app", org.String(), user.String()}, got)

	require.NoError(t, dbx.InOrg(ctx, pool, org, uuid.Nil, func(tx pgx.Tx) error { got = state(t, tx); return nil }))
	assert.Equal(t, txState{"werbot_app", org.String(), ""}, got, "no user: werbot.user_id is empty")

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	after := state(t, conn)
	assert.Equal(t, [2]string{"", ""}, [2]string{after.org, after.user}, "the context ends with the transaction")
	assert.NotEqual(t, "werbot_system", after.role)
}

// A nil organization is refused before the pool is touched.
func TestInOrgNilOrg(t *testing.T) {
	pool, _ := tracedPool(t)
	ctx := context.Background()
	require.NoError(t, dbx.InOrg(ctx, pool, uuid.New(), uuid.Nil, func(pgx.Tx) error { return nil }), "control")
	before := pool.Stat().AcquireCount()
	called := false
	fn := func(pgx.Tx) error { called = true; return nil }
	require.ErrorIs(t, dbx.InOrg(ctx, pool, uuid.Nil, uuid.New(), fn), dbx.ErrNoOrg)
	require.ErrorIs(t, dbx.InOrgReadOnly(ctx, pool, uuid.Nil, uuid.New(), fn), dbx.ErrNoOrg)
	assert.False(t, called)
	assert.Equal(t, before, pool.Stat().AcquireCount())
}

func TestSystemSetsRole(t *testing.T) {
	pool, log := tracedPool(t)
	ctx := context.Background()
	log.reset()
	var got txState
	require.NoError(t, dbx.System(ctx, pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
		assert.Equal(t, []string{"BEGIN; SET LOCAL ROLE werbot_system"}, log.reset(), "one round trip before fn")
		got = state(t, tx)
		return nil
	}))
	assert.Equal(t, txState{"werbot_system", "", ""}, got)

	before := pool.Stat().AcquireCount()
	err := dbx.System(ctx, pool, "", func(pgx.Tx) error { return nil })
	assert.EqualError(t, err, "dbx: system reason required")
	assert.Equal(t, before, pool.Stat().AcquireCount(), "no Acquire without a reason")
}

// metricsText is the exposition of reg.
func metricsText(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, err := io.ReadAll(rec.Body)
	require.NoError(t, err)
	return string(b)
}

func TestSystemMetric(t *testing.T) {
	pool, _ := tracedPool(t)
	ctx := context.Background()
	reg := metrics.NewRegistry()
	dbx.Instrument(reg)
	assert.Contains(t, metricsText(t, reg), `werbot_db_system_tx_total{reason="maintenance"} 0`, "every reason is registered")
	for range 2 {
		require.NoError(t, dbx.System(ctx, pool, dbx.ReasonMaintenance, func(pgx.Tx) error { return nil }))
	}
	require.NoError(t, dbx.SystemAsync(pool, dbx.ReasonRate, func(r *dbx.Read) error { return r.QueryRow(ctx, "SELECT 1").Scan(new(int)) }))
	out := metricsText(t, reg)
	assert.Contains(t, out, `werbot_db_system_tx_total{reason="maintenance"} 2`)
	assert.Contains(t, out, `werbot_db_system_tx_total{reason="rate"} 1`)
	assert.Contains(t, out, `werbot_db_system_tx_total{reason="login"} 0`)
}

// An error or a panic of fn rolls back, in InOrg and in System; the panic
// goes on to the caller.
func TestRollbackOnError(t *testing.T) {
	pool, _ := tracedPool(t)
	ctx := context.Background()
	// insert adds the organization id named name: werbot_app may write only
	// the organization of its context.
	insert := func(id uuid.UUID, name string) func(pgx.Tx) error {
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "INSERT INTO organization (id, name) VALUES ($1, $2)", id, name)
			return err
		}
	}
	kept := uuid.New()
	require.NoError(t, dbx.InOrg(ctx, pool, kept, uuid.Nil, insert(kept, "kept")), "control: a commit")
	require.Equal(t, 1, orgCount(t, pool, "kept"))

	boom, org := errors.New("boom"), uuid.New()
	failing := func(tx pgx.Tx) error { require.NoError(t, insert(org, "rolled")(tx)); return boom }
	require.ErrorIs(t, dbx.InOrg(ctx, pool, org, uuid.Nil, failing), boom)
	require.ErrorIs(t, dbx.System(ctx, pool, dbx.ReasonMaintenance, failing), boom)
	panicking := func(tx pgx.Tx) error { require.NoError(t, insert(org, "rolled")(tx)); panic("boom") }
	assert.PanicsWithValue(t, "boom", func() { _ = dbx.InOrg(ctx, pool, org, uuid.Nil, panicking) })
	assert.PanicsWithValue(t, "boom", func() { _ = dbx.System(ctx, pool, dbx.ReasonMaintenance, panicking) })
	assert.Zero(t, orgCount(t, pool, "rolled"))
	assert.Zero(t, pool.Stat().AcquiredConns(), "every connection went back")
}

func TestInOrgReadOnly(t *testing.T) {
	pool, log := tracedPool(t)
	ctx := context.Background()
	org, user := uuid.New(), uuid.New()
	log.reset()
	require.NoError(t, dbx.InOrgReadOnly(ctx, pool, org, user, func(tx pgx.Tx) error {
		sent := log.reset()
		require.Len(t, sent, 1, "one round trip before fn: %q", sent)
		assert.True(t, strings.HasPrefix(sent[0], "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL ROLE werbot_app;"), sent[0])
		assert.Equal(t, txState{"werbot_app", org.String(), user.String()}, state(t, tx))
		var iso, ro string
		require.NoError(t, tx.QueryRow(ctx, "SELECT current_setting('transaction_isolation'), current_setting('transaction_read_only')").Scan(&iso, &ro))
		assert.Equal(t, [2]string{"repeatable read", "on"}, [2]string{iso, ro})
		return nil
	}))
	err := dbx.InOrgReadOnly(ctx, pool, org, user, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO organization (name) VALUES ('ro')")
		return err
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "25006", pgErr.Code, "read-only transaction")
}

// ReadInOrg and WriteInOrgAsync run as werbot_app with the context,
// SystemAsync as werbot_system and counted; each stays one batch.
func TestReadHelpersSetRole(t *testing.T) {
	pool, log := tracedPool(t)
	ctx := context.Background()
	org := uuid.New()
	reg := metrics.NewRegistry()
	dbx.Instrument(reg)
	read := func(dst *txState) func(r *dbx.Read) error {
		return func(r *dbx.Read) error { return r.QueryRow(ctx, stateSQL).Scan(&dst.role, &dst.org, &dst.user) }
	}
	log.reset()
	var got txState
	require.NoError(t, dbx.ReadInOrg(pool, org, uuid.Nil, read(&got)))
	assert.Equal(t, txState{"werbot_app", org.String(), ""}, got)
	sent := log.reset()
	require.Len(t, sent, 5, "one batch: %q", sent)
	assert.Equal(t, "batch:SET LOCAL ROLE werbot_app", sent[1])

	require.NoError(t, dbx.WriteInOrgAsync(pool, org, uuid.Nil, read(&got)))
	assert.Equal(t, txState{"werbot_app", org.String(), ""}, got)
	assert.Equal(t, "batch:SET LOCAL ROLE werbot_app", log.reset()[1])

	require.NoError(t, dbx.SystemAsync(pool, dbx.ReasonRate, read(&got)))
	assert.Equal(t, txState{"werbot_system", "", ""}, got)
	assert.Equal(t, "batch:SET LOCAL ROLE werbot_system", log.reset()[1])
	assert.Contains(t, metricsText(t, reg), `werbot_db_system_tx_total{reason="rate"} 1`)
}

// TestAsSystem: fn sees every organization, and what comes after it only its own again, also
// after an error that keeps the transaction.
func TestAsSystem(t *testing.T) {
	pool, _ := tracedPool(t)
	ctx := t.Context()
	org, user := uuid.New(), uuid.New()
	app := txState{"werbot_app", org.String(), user.String()}
	stop := errors.New("stop")
	require.NoError(t, dbx.InOrg(ctx, pool, org, user, func(tx pgx.Tx) error {
		for _, want := range []error{nil, stop} {
			require.ErrorIs(t, dbx.AsSystem(ctx, tx, dbx.ReasonMaintenance, func() error {
				assert.Equal(t, "werbot_system", state(t, tx).role)
				return want
			}), want)
			assert.Equal(t, app, state(t, tx))
		}
		require.Error(t, dbx.AsSystem(ctx, tx, "", func() error { t.Error("fn ran without a reason"); return nil }))
		assert.Equal(t, app, state(t, tx))
		return nil
	}))
}
