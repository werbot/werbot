package db_test

import (
	"io"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A login without CREATEROLE that is not a member of the roles gets
// ErrRolesMissing; the same kind of login made a member passes.
func TestEnsureRolesWithoutMembership(t *testing.T) {
	user, dbName, url := loginDB(t, "")
	member(t, user, dbName)
	require.NoError(t, db.EnsureRoles(t.Context(), openPool(t, url)), "control: a member passes")

	_, _, url = loginDB(t, "")
	err := db.EnsureRoles(t.Context(), openPool(t, url))
	require.ErrorIs(t, err, db.ErrRolesMissing)
	assert.Contains(t, err.Error(), `database roles missing: run "werbot-server migrate --print-roles-sql"`)
	assert.Contains(t, err.Error(), "is not a member of the roles and may not create them")
}

// A login without CREATEROLE that owns its database and whose membership a
// DBA granted elsewhere: EnsureRoles grants schema public itself. A login
// that does not own the database cannot, and gets ErrRolesMissing until the
// DBA's roles SQL has granted schema public in that database.
func TestEnsureRolesSchemaGrantsWithoutCreateRole(t *testing.T) {
	user, dbName, url := loginDB(t, "")
	_, other, _ := loginDB(t, "")
	member(t, user, other) // roles + membership; schema grants land in the other database
	pool := openPool(t, url)
	require.False(t, queryOne[bool](t, pool, "SELECT has_schema_privilege('werbot_owner', 'public', 'CREATE')"))

	require.NoError(t, db.EnsureRoles(t.Context(), pool))
	assert.True(t, queryOne[bool](t, pool, "SELECT has_schema_privilege('werbot_owner', 'public', 'USAGE') AND has_schema_privilege('werbot_owner', 'public', 'CREATE')"))
	assert.True(t, queryOne[bool](t, pool, "SELECT has_schema_privilege('werbot_app', 'public', 'USAGE')"))

	// The same login in a database another login owns, schema never granted.
	_, foreign, _ := loginDB(t, "")
	foreignPool := openPool(t, strings.Replace(url, "/"+dbName+"?", "/"+foreign+"?", 1))
	err := db.EnsureRoles(t.Context(), foreignPool)
	require.ErrorIs(t, err, db.ErrRolesMissing)
	assert.Contains(t, err.Error(), "schema public")

	member(t, user, foreign) // the DBA's roles SQL, run in that database
	require.NoError(t, db.EnsureRoles(t.Context(), foreignPool))
}

// After EnsureRoles the login holds no privilege on the tables it owned: the
// reads of a dump (LOCK TABLE, COPY TO) as the login itself, without SET
// ROLE, are refused with 42501; the same reads succeed before.
func TestLoginReadsNoTableAfterTransfer(t *testing.T) {
	user, dbName, url := loginDB(t, "")
	pool := openPool(t, url)
	_, err := pool.Exec(t.Context(), "CREATE TABLE t_data (x int)")
	require.NoError(t, err)
	lock := func() error {
		return pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "LOCK TABLE t_data IN ACCESS SHARE MODE")
			return err
		})
	}
	copyTo := func() error {
		return pool.AcquireFunc(t.Context(), func(c *pgxpool.Conn) error {
			_, err := c.Conn().PgConn().CopyTo(t.Context(), io.Discard, "COPY t_data TO STDOUT")
			return err
		})
	}
	require.NoError(t, lock(), "control: the owner locks its table")
	require.NoError(t, copyTo(), "control: the owner copies its table")

	member(t, user, dbName)
	require.NoError(t, db.EnsureRoles(t.Context(), pool))
	for name, read := range map[string]func() error{"LOCK TABLE": lock, "COPY TO": copyTo} {
		var pgErr *pgconn.PgError
		require.ErrorAs(t, read(), &pgErr, name)
		assert.Equal(t, "42501", pgErr.Code, name)
	}
}

// Every object of public the login owns moves to werbot_owner, except
// extension members; sequences follow their table; a second run changes
// nothing.
func TestEnsureRolesTransfersOwnership(t *testing.T) {
	user, dbName, url := loginDB(t, "")
	member(t, user, dbName)
	// An extension member the login owns (a DBA moved it): it must stay.
	dbtest.ExecIn(t, dbName, "CREATE EXTENSION pgcrypto", "ALTER FUNCTION digest(text, text) OWNER TO "+user)
	pool := openPool(t, url)
	_, err := pool.Exec(t.Context(), `
		CREATE TABLE t_ident (id int GENERATED ALWAYS AS IDENTITY, s serial);
		CREATE SEQUENCE t_free_seq;
		CREATE TABLE t_part (d date) PARTITION BY RANGE (d);
		CREATE TABLE t_part_1 PARTITION OF t_part FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
		CREATE VIEW t_view AS SELECT 1 AS x;
		CREATE MATERIALIZED VIEW t_mview AS SELECT 1 AS x;
		CREATE FUNCTION t_func() RETURNS int LANGUAGE sql AS 'SELECT 1';
		CREATE PROCEDURE t_proc() LANGUAGE sql AS 'SELECT 1';
		CREATE TYPE t_enum AS ENUM ('a');
		CREATE DOMAIN t_domain AS int;
		CREATE TYPE t_comp AS (a int)`)
	require.NoError(t, err)
	const mine = `SELECT
		(SELECT count(*) FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relowner = session_user::regrole
			AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e'))
		+ (SELECT count(*) FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace AND p.proowner = session_user::regrole
			AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = p.oid AND d.deptype = 'e'))
		+ (SELECT count(*) FROM pg_type y WHERE y.typnamespace = 'public'::regnamespace AND y.typowner = session_user::regrole
			AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = y.oid AND d.deptype = 'e')
			AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = y.typelem AND d.deptype = 'e'))`
	require.Positive(t, queryOne[int](t, pool, mine), "control: the login owns its objects")
	const extOwner = "SELECT proowner::regrole::text FROM pg_proc WHERE oid = 'digest(text, text)'::regprocedure"
	require.Equal(t, user, queryOne[string](t, pool, extOwner), "control: the extension's function")

	require.NoError(t, db.EnsureRoles(t.Context(), pool))
	assert.Zero(t, queryOne[int](t, pool, mine), "nothing outside extensions stays with the login")
	for _, rel := range []string{"t_ident", "t_ident_id_seq", "t_ident_s_seq", "t_free_seq", "t_part", "t_part_1", "t_view", "t_mview"} {
		assert.Equal(t, db.RoleOwner, queryOne[string](t, pool, "SELECT relowner::regrole::text FROM pg_class WHERE oid = $1::regclass", rel), rel)
	}
	for _, typ := range []string{"t_enum", "t_domain", "t_comp"} {
		assert.Equal(t, db.RoleOwner, queryOne[string](t, pool, "SELECT typowner::regrole::text FROM pg_type WHERE oid = $1::regtype", typ), typ)
	}
	assert.Equal(t, db.RoleOwner, queryOne[string](t, pool, "SELECT proowner::regrole::text FROM pg_proc WHERE oid = 't_func'::regproc"))
	assert.Equal(t, db.RoleOwner, queryOne[string](t, pool, "SELECT proowner::regrole::text FROM pg_proc WHERE proname = 't_proc'"))
	assert.Equal(t, user, queryOne[string](t, pool, extOwner), "extension members stay")

	require.NoError(t, db.EnsureRoles(t.Context(), pool), "a second run")
}

// After EnsureRoles and Reset a db.OpenBootstrap pool runs as werbot_owner,
// so what db.Migrate creates belongs to it; a login that may not SET ROLE
// werbot_owner keeps its own role without an error.
func TestOpenBootstrapRunsAsOwner(t *testing.T) {
	user, dbName, url := loginDB(t, "")
	member(t, user, dbName)
	pool, err := db.OpenBootstrap(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, db.EnsureRoles(t.Context(), pool))
	pool.Reset()
	assert.Equal(t, db.RoleOwner, queryOne[string](t, pool, "SELECT current_user::text"))
	assert.Equal(t, user, queryOne[string](t, pool, "SELECT session_user::text"))

	sqlDB := stdlib.OpenDBFromPool(pool)
	err = db.Migrate(t.Context(), sqlDB, fstest.MapFS{"00001_t.sql": {Data: []byte(
		"-- +goose Up\nCREATE TABLE t (x int);\n-- +goose Down\nDROP TABLE t;\n")}})
	require.NoError(t, sqlDB.Close())
	require.NoError(t, err)
	for _, rel := range []string{"t", "goose_db_version"} {
		assert.Equal(t, db.RoleOwner, queryOne[string](t, pool, "SELECT relowner::regrole::text FROM pg_class WHERE oid = $1::regclass", rel), rel)
	}

	other, _, otherURL := loginDB(t, "")
	plain, err := db.OpenBootstrap(t.Context(), otherURL)
	require.NoError(t, err)
	t.Cleanup(plain.Close)
	assert.Equal(t, other, queryOne[string](t, plain, "SELECT current_user::text"))
}
