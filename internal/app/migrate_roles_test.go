package app

import (
	"bytes"
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// runMigrate runs werbot-server migrate args with vars and returns its stdout and stderr.
func runMigrate(t *testing.T, vars map[string]string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	e := cli.Env{Getenv: env(vars), Stdout: &out, Stderr: &errOut}
	err = cli.Execute(t.Context(), NewRootCommand(e, Options{}), append([]string{"migrate"}, args...))
	return out.String(), errOut.String(), err
}

// --print-roles-sql prints RolesSQL for the user of WERBOT_DATABASE_URL and
// never connects (the URL points at a closed port).
func TestMigratePrintRolesSQL(t *testing.T) {
	out, errOut, err := runMigrate(t, map[string]string{
		"WERBOT_DATABASE_URL": "postgres://werbot_login@127.0.0.1:1/werbot?sslmode=disable&connect_timeout=1",
	}, "--print-roles-sql")
	require.NoError(t, err)
	assert.Equal(t, db.RolesSQL("werbot_login"), out)
	assert.Empty(t, errOut)

	_, _, err = runMigrate(t, nil, "--print-roles-sql")
	assert.EqualError(t, err, "WERBOT_DATABASE_URL: required")
}

// A login without CREATEROLE and without the roles: migrate writes the
// roles SQL and the reason to stderr, exits 2 and migrates nothing. Once a
// DBA has run that SQL, the same migrate passes and werbot_owner owns the schema.
func TestMigrateExitsTwoWithoutRoles(t *testing.T) {
	user, password := dbtest.Role(t, "")
	dbName, url := dbtest.Database(t, user, password)
	vars := map[string]string{"WERBOT_DATABASE_URL": url, "WERBOT_PUBLIC_URL": testPublicURL, "WERBOT_SECRET_KEY": testSecretKey}

	_, stderr, err := runMigrate(t, vars)
	var ec interface{ ExitCode() int }
	require.ErrorAs(t, err, &ec)
	assert.Equal(t, 2, ec.ExitCode())
	require.ErrorIs(t, err, db.ErrRolesMissing)
	assert.Contains(t, stderr, "GRANT werbot_owner")
	assert.Contains(t, stderr, db.RolesSQL(user))
	assert.Contains(t, stderr, `database roles missing: run "werbot-server migrate --print-roles-sql"`)
	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(t.Context()) })
	var migrated bool
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT to_regclass('goose_db_version') IS NOT NULL").Scan(&migrated))
	assert.False(t, migrated, "nothing migrated without the roles")

	dbtest.RolesIn(t, dbName, user)
	_, _, err = runMigrate(t, vars)
	require.NoError(t, err, "the printed SQL is enough")
	var owner string
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT relowner::regrole::text FROM pg_class WHERE oid = 'organization'::regclass").Scan(&owner))
	assert.Equal(t, db.RoleOwner, owner)
}

// A login that is only a member of the roles can put the audit export in order after a move:
// werbot-server migrate does it, and the server at its start.
func TestStartKeepsExportOrder(t *testing.T) {
	user, password := dbtest.Role(t, "")
	dbName, url := dbtest.Database(t, user, password)
	dbtest.RolesIn(t, dbName, user)
	vars := map[string]string{"WERBOT_DATABASE_URL": url, "WERBOT_PUBLIC_URL": testPublicURL, "WERBOT_SECRET_KEY": testSecretKey}
	migrate := func() error {
		_, _, err := runMigrate(t, vars)
		return err
	}
	require.NoError(t, migrate())
	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	_, err = conn.Exec(t.Context(), `SET ROLE werbot_system;
		WITH o AS (INSERT INTO organization (name) VALUES ('test') RETURNING id)
		INSERT INTO audit_sink (org_id, name, kind, format, categories) SELECT id, 'siem', 'webhook', 'native', '{audit}' FROM o`)
	require.NoError(t, err)
	state := func() (offset int64, cluster string) {
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT xid_offset, xid_cluster FROM installation").Scan(&offset, &cluster))
		return offset, cluster
	}
	offset, cluster := state()
	assert.Zero(t, offset)
	assert.NotEmpty(t, cluster)

	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil)
	require.NoError(t, err)
	server := func() error {
		_, err := bootstrap(t.Context(), url, box, nil)
		return err
	}
	for name, start := range map[string]func() error{"migrate": migrate, "server": server} {
		_, err = conn.Exec(t.Context(), "UPDATE audit_sink SET cursor_xid = (cursor_xid::text::bigint + 1000000000)::text::xid8")
		require.NoError(t, err)
		require.NoError(t, start(), name)
		next, again := state()
		assert.Greater(t, next, offset, name)
		assert.Equal(t, cluster, again)
		offset = next
	}
}
