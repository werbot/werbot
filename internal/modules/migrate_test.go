package modules

import (
	"errors"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

func TestMigrateModules(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	sqlDB := stdlib.OpenDBFromPool(dbtest.OwnerPool(t, pool)) // module migrations run as werbot_owner
	t.Cleanup(func() { _ = sqlDB.Close() })
	ctx := t.Context()
	count := func(sql string) int {
		t.Helper()
		var n int
		require.NoError(t, sys.QueryRow(ctx, sql).Scan(&n))
		return n
	}
	core := count("SELECT count(*) FROM goose_db_version")
	mods := []sdk.Module{
		{Name: "t", Init: noopInit, Migrations: fstest.MapFS{
			"migrations/00001_t.sql": {Data: []byte("-- +goose Up\nCREATE TABLE ee_t (id int);\n-- +goose Down\nDROP TABLE ee_t;\n")},
		}},
		{Name: "none", Init: noopInit},
	}

	require.NoError(t, Migrate(ctx, sqlDB, mods))
	require.NoError(t, Migrate(ctx, sqlDB, mods), "again: nothing to do")
	assert.Equal(t, 1, count("SELECT count(*) FROM pg_tables WHERE tablename = 'ee_t'"))
	assert.Equal(t, 1, count("SELECT count(*) FROM goose_db_version_ee_t WHERE version_id = 1"))
	assert.Zero(t, count("SELECT count(*) FROM pg_tables WHERE tablename = 'goose_db_version_ee_none'"))
	assert.Equal(t, core, count("SELECT count(*) FROM goose_db_version"), "core history untouched")

	bad := []sdk.Module{{Name: "bad", Init: noopInit, Migrations: fstest.MapFS{
		"migrations/00001_bad.sql": {Data: []byte("-- +goose Up\nCREATE TABLE;\n")},
	}}}
	assert.ErrorContains(t, Migrate(ctx, sqlDB, bad), `module "bad": migrate:`)
}

// TestMigrateModuleVersionTableReadOnly: like the core goose_db_version
// (00761), werbot_app only reads a module's version table; werbot_app still
// writes the module's own tables and werbot_system the version table.
func TestMigrateModuleVersionTableReadOnly(t *testing.T) {
	pool, _ := dbtest.New(t)
	sqlDB := stdlib.OpenDBFromPool(dbtest.OwnerPool(t, pool))
	t.Cleanup(func() { _ = sqlDB.Close() })
	ctx := t.Context()
	require.NoError(t, Migrate(ctx, sqlDB, []sdk.Module{{Name: "t", Init: noopInit, Migrations: fstest.MapFS{
		"migrations/00001_t.sql": {Data: []byte("-- +goose Up\nCREATE TABLE ee_t (id int);\n-- +goose Down\nDROP TABLE ee_t;\n")},
	}}}))

	_, err := pool.Exec(ctx, "INSERT INTO ee_t VALUES (1)")
	require.NoError(t, err, "positive control: werbot_app writes the module's table")
	var n int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM goose_db_version_ee_t").Scan(&n), "werbot_app reads the version table")
	assert.Positive(t, n)
	for _, q := range []string{
		"INSERT INTO goose_db_version_ee_t (version_id, is_applied) VALUES (99, true)",
		"UPDATE goose_db_version_ee_t SET is_applied = false",
		"DELETE FROM goose_db_version_ee_t",
		"TRUNCATE goose_db_version_ee_t",
	} {
		_, err := pool.Exec(ctx, q)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "%s: %v", q, err)
		assert.Equal(t, "42501", pgErr.Code, q)
	}
	var sysWrites bool
	require.NoError(t, dbtest.SystemPool(t, pool).QueryRow(ctx,
		`SELECT bool_and(has_table_privilege('werbot_system', 'goose_db_version_ee_t', p))
		FROM unnest('{INSERT,UPDATE,DELETE}'::text[]) p`).Scan(&sysWrites))
	assert.True(t, sysWrites, "werbot_system keeps the writes, as on goose_db_version")
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM goose_db_version_ee_t").Scan(&n))
	assert.Positive(t, n, "the history is unchanged")
}
