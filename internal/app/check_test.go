package app

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/sdk"
)

// catalogueSQL is everything of the catalogue that a statement of a migration
// could change, without the statistics that autovacuum writes.
const catalogueSQL = `SELECT concat_ws(E'\n',
	(SELECT string_agg(concat_ws(' ', oid, nspname, nspowner, nspacl), ',' ORDER BY oid) FROM pg_namespace WHERE nspname !~ '^pg_(toast_)?temp'),
	(SELECT string_agg(concat_ws(' ', oid, relname, relkind, relowner, relacl, relfilenode, relrowsecurity), ',' ORDER BY oid) FROM pg_class),
	(SELECT string_agg(concat_ws(' ', attrelid, attname, atttypid, attnotnull, attacl), ',' ORDER BY attrelid, attnum) FROM pg_attribute),
	(SELECT string_agg(concat_ws(' ', oid, proname, proowner, proacl), ',' ORDER BY oid) FROM pg_proc),
	(SELECT string_agg(concat_ws(' ', oid, typname), ',' ORDER BY oid) FROM pg_type),
	(SELECT string_agg(concat_ws(' ', oid, conname), ',' ORDER BY oid) FROM pg_constraint),
	(SELECT string_agg(concat_ws(' ', oid, polname), ',' ORDER BY oid) FROM pg_policy),
	(SELECT string_agg(concat_ws(' ', oid, tgname), ',' ORDER BY oid) FROM pg_trigger),
	(SELECT string_agg(concat_ws(' ', oid, defaclacl), ',' ORDER BY oid) FROM pg_default_acl),
	(SELECT string_agg(extname, ',' ORDER BY oid) FROM pg_extension))`

// schemaOf is the catalogue of the database at url and the rows of its
// version tables.
func schemaOf(t *testing.T, url string) string {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	defer conn.Close(context.WithoutCancel(t.Context()))
	var out string
	require.NoError(t, conn.QueryRow(t.Context(), catalogueSQL).Scan(&out))
	for _, table := range []string{"goose_db_version", "river_migration"} {
		var exists bool
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists))
		if !exists {
			continue
		}
		var rows string
		_, err := conn.Exec(t.Context(), "SET ROLE werbot_owner")
		require.NoError(t, err)
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT string_agg(v::text, ',' ORDER BY v::text) FROM "+table+" v").Scan(&rows))
		out += "\n" + rows
	}
	return out
}

func migrateVars(url string) map[string]string {
	return map[string]string{"WERBOT_DATABASE_URL": url, "WERBOT_PUBLIC_URL": testPublicURL, "WERBOT_SECRET_KEY": testSecretKey}
}

func requirePending(t *testing.T, err error) {
	t.Helper()
	var ec interface{ ExitCode() int }
	require.ErrorAs(t, err, &ec)
	require.Equal(t, 3, ec.ExitCode())
}

// TestMigrateCheckEmpty: on an empty database everything is pending and the
// check leaves it empty; after migrate it is up to date.
func TestMigrateCheckEmpty(t *testing.T) {
	user, password := dbtest.Role(t, "")
	dbName, url := dbtest.Database(t, user, password)
	dbtest.RolesIn(t, dbName, user)
	before := schemaOf(t, url)

	out, errOut, err := runMigrate(t, migrateVars(url), "--check")
	requirePending(t, err)
	assert.Empty(t, out)
	assert.True(t, strings.HasPrefix(errOut, "pending migrations: core 00001, core 000"), errOut)
	assert.True(t, strings.HasSuffix(errOut, fmt.Sprintf(", river %05d\n", jobs.SchemaVersion())), errOut)
	assert.Contains(t, errOut, ", river 00001, ")
	assert.Equal(t, before, schemaOf(t, url), "nothing written")

	_, _, err = runMigrate(t, migrateVars(url))
	require.NoError(t, err)
	assert.NotEqual(t, before, schemaOf(t, url), "positive control: the comparison sees a migration")
	out, _, err = runMigrate(t, migrateVars(url), "--check")
	require.NoError(t, err)
	assert.Equal(t, "schema up to date\n", out)
}

// TestMigrateCheckCurrent: a current database is up to date and stays as it
// is; without its last versions the check names them and does not apply them.
func TestMigrateCheckCurrent(t *testing.T) {
	pool, url := dbtest.New(t)
	owner := dbtest.OwnerPool(t, pool)
	before := schemaOf(t, url)
	out, _, err := runMigrate(t, migrateVars(url), "--check")
	require.NoError(t, err)
	assert.Equal(t, "schema up to date\n", out)
	assert.Equal(t, before, schemaOf(t, url), "nothing written")

	var core, river int
	require.NoError(t, owner.QueryRow(t.Context(), "DELETE FROM goose_db_version WHERE version_id = (SELECT max(version_id) FROM goose_db_version) RETURNING version_id").Scan(&core))
	require.NoError(t, owner.QueryRow(t.Context(), "DELETE FROM river_migration WHERE version = (SELECT max(version) FROM river_migration) RETURNING version").Scan(&river))
	before = schemaOf(t, url)
	out, errOut, err := runMigrate(t, migrateVars(url), "--check")
	requirePending(t, err)
	assert.Empty(t, out)
	assert.Equal(t, fmt.Sprintf("pending migrations: core %05d, river %05d\n", core, river), errOut)
	assert.Equal(t, before, schemaOf(t, url), "nothing written")
}

// TestMigrateCheckModules: the modules of the binary count, in order between
// the core and River.
func TestMigrateCheckModules(t *testing.T) {
	_, url := dbtest.New(t)
	file := &fstest.MapFile{Data: []byte("-- +goose Up\nSELECT 1;\n")}
	mods := []sdk.Module{
		{Name: "test", Migrations: fstest.MapFS{"migrations/00001_a.sql": file, "migrations/00012_b.sql": file}},
		{Name: "none"},
		{Name: "first", Migrations: fstest.MapFS{"migrations/00003_a.sql": file}},
	}
	check := func() (out, errOut bytes.Buffer, err error) {
		err = checkSchema(t.Context(), cli.Env{Stdout: &out, Stderr: &errOut}, url, mods)
		return out, errOut, err
	}
	_, errOut, err := check()
	requirePending(t, err)
	assert.Equal(t, "pending migrations: ee_first 00003, ee_test 00001, ee_test 00012\n", errOut.String())

	_, err = bootstrap(t.Context(), url, nil, mods)
	require.NoError(t, err)
	out, _, err := check()
	require.NoError(t, err)
	assert.Equal(t, "schema up to date\n", out.String())
}

// TestMigrateCheckRoles: without the roles the check is an error, not exit 2 or 3.
func TestMigrateCheckRoles(t *testing.T) {
	user, password := dbtest.Role(t, "")
	_, url := dbtest.Database(t, user, password)
	out, errOut, err := runMigrate(t, migrateVars(url), "--check")
	require.ErrorIs(t, err, db.ErrRolesMissing)
	require.ErrorContains(t, err, `database roles missing: run "werbot-server migrate --print-roles-sql"`)
	var ec interface{ ExitCode() int }
	assert.NotErrorAs(t, err, &ec, "exit 1")
	assert.Empty(t, out+errOut)

	_, _, err = runMigrate(t, nil, "--check", "--print-roles-sql")
	require.ErrorContains(t, err, "none of the others can be")
}

// TestMigrateCheckBeforeRoles: in a database of a release before the roles the
// login owns the version table. The check reads it and changes no owner.
func TestMigrateCheckBeforeRoles(t *testing.T) {
	user, password := dbtest.Role(t, "")
	dbName, url := dbtest.Database(t, user, password)
	dbtest.RolesIn(t, dbName, user)
	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	_, err = conn.Exec(t.Context(), `CREATE TABLE goose_db_version (id serial PRIMARY KEY, version_id bigint NOT NULL, is_applied boolean NOT NULL, tstamp timestamp NOT NULL DEFAULT now());
		INSERT INTO goose_db_version (version_id, is_applied) VALUES (0, true), (1, true)`)
	require.NoError(t, err)
	out, errOut, err := runMigrate(t, migrateVars(url), "--check")
	requirePending(t, err)
	assert.Empty(t, out)
	assert.True(t, strings.HasPrefix(errOut, "pending migrations: core 00002, "), errOut)
	var owner string
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT relowner::regrole::text FROM pg_class WHERE oid = 'goose_db_version'::regclass").Scan(&owner))
	assert.Equal(t, user, owner)
}

// TestMigrateCheckNoLock: the check does not wait for a bootstrap that runs.
func TestMigrateCheckNoLock(t *testing.T) {
	pool, url := dbtest.New(t)
	require.NoError(t, db.WithLock(t.Context(), dbtest.LoginPool(t, pool), db.BootstrapLock, func(context.Context) error {
		start := time.Now()
		_, _, err := runMigrate(t, migrateVars(url), "--check")
		assert.Less(t, time.Since(start), 5*time.Second)
		return err
	}))
}
