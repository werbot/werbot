package modules

import (
	"testing"
	"testing/fstest"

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
