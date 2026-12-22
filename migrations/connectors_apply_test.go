package migrations_test

import (
	"context"
	"database/sql"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

func openEmpty(t *testing.T) *sql.DB {
	t.Helper()
	sqlDB, err := sql.Open("pgx", dbtest.Empty(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return sqlDB
}

// subset returns the migrations whose version satisfies keep.
func subset(t *testing.T, keep func(version int) bool) fs.FS {
	t.Helper()
	out := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.FS, ".")
	require.NoError(t, err)
	for _, e := range entries {
		version, err := strconv.Atoi(strings.SplitN(e.Name(), "_", 2)[0])
		require.NoError(t, err)
		if !keep(version) {
			continue
		}
		data, err := fs.ReadFile(migrations.FS, e.Name())
		require.NoError(t, err)
		out[e.Name()] = &fstest.MapFile{Data: data}
	}
	return out
}

func tableExists(t *testing.T, sqlDB *sql.DB, name string) bool {
	t.Helper()
	var found bool
	require.NoError(t, sqlDB.QueryRow("SELECT to_regclass($1) IS NOT NULL", name).Scan(&found))
	return found
}

func sessionParentExists(t *testing.T, sqlDB *sql.DB) bool {
	t.Helper()
	var n int
	require.NoError(t, sqlDB.QueryRow(parentColumn).Scan(&n))
	return n == 1
}

// The track migrations (01000 and up) apply on the phase-3 schema and the
// later numbers (00460 and up) still apply afterwards; down to 00999 removes
// only the track.
func TestConnectorMigrationsIndependent(t *testing.T) {
	ctx := context.Background()
	sqlDB := openEmpty(t)

	require.NoError(t, db.Migrate(ctx, sqlDB, subset(t, func(v int) bool { return v <= 421 || v >= 1000 })))
	assert.True(t, tableExists(t, sqlDB, "app_session"))
	assert.True(t, tableExists(t, sqlDB, "oidc_app_client"))
	assert.True(t, tableExists(t, sqlDB, "saml_idp_key"))
	assert.True(t, sessionParentExists(t, sqlDB))
	assert.False(t, tableExists(t, sqlDB, "license"), "positive control: the later migrations are not there yet")

	require.NoError(t, db.Migrate(ctx, sqlDB, migrations.FS))
	assert.True(t, tableExists(t, sqlDB, "license"), "the missed numbers applied after 01003")

	// goose rolls back from the most recently applied row, so a database
	// that applied 00460+ after 01003 cannot go down-to 00999; a database
	// migrated in version order can.
	ordered := openEmpty(t)
	require.NoError(t, db.Migrate(ctx, ordered, migrations.FS))
	p, err := goose.NewProvider(goose.DialectPostgres, ordered, migrations.FS, goose.WithAllowOutofOrder(true))
	require.NoError(t, err)
	_, err = p.DownTo(ctx, 999)
	require.NoError(t, err)
	assert.False(t, tableExists(t, ordered, "app_session"))
	assert.False(t, tableExists(t, ordered, "gateway_tls_cert"))
	assert.False(t, tableExists(t, ordered, "oidc_app_client"))
	assert.False(t, tableExists(t, ordered, "saml_idp_key"))
	assert.False(t, sessionParentExists(t, ordered))
	assert.True(t, tableExists(t, ordered, "license"), "down touches only the track")

	require.NoError(t, db.Migrate(ctx, ordered, migrations.FS))
	assert.True(t, tableExists(t, ordered, "app_session"), "up again")
}

// With the isolation stage's function in the database the track calls it for
// its tables with an organization; a stand-in records the calls (no role is involved).
func TestTrackMigrationsCallOrgRLS(t *testing.T) {
	ctx := context.Background()
	sqlDB := openEmpty(t)
	_, err := sqlDB.ExecContext(ctx, `CREATE TABLE rls_calls (tbl text);
		CREATE FUNCTION werbot_org_rls(t regclass) RETURNS void LANGUAGE sql AS $$ INSERT INTO rls_calls VALUES (t::text) $$`)
	require.NoError(t, err)

	require.NoError(t, db.Migrate(ctx, sqlDB, migrations.FS))
	rows, err := sqlDB.QueryContext(ctx, "SELECT tbl FROM rls_calls ORDER BY tbl")
	require.NoError(t, err)
	defer rows.Close()
	var got []string
	for rows.Next() {
		var tbl string
		require.NoError(t, rows.Scan(&tbl))
		got = append(got, tbl)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"app_login_code", "app_session", "gateway_tls_cert", "oidc_app_client", "saml_idp_key"}, got)
}

// A superuser migrator on a fresh database passes up and down while the
// cluster has the isolation stage's roles: the track never switches role on
// the way up, and on the way down only in a database that stage prepared.
func TestTrackMigrationsAsSuperuser(t *testing.T) {
	ctx := context.Background()
	u, err := url.Parse(dbtest.Empty(t))
	require.NoError(t, err)
	u.User = url.UserPassword("postgres", "password") // the test cluster's superuser, as in dbtest
	sqlDB, err := sql.Open("pgx", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	var super bool
	require.NoError(t, sqlDB.QueryRow("SELECT rolsuper FROM pg_roles WHERE rolname = session_user").Scan(&super))
	require.True(t, super, "precondition: the migrator is a superuser")
	var roles int
	require.NoError(t, sqlDB.QueryRow("SELECT count(*) FROM pg_roles WHERE rolname LIKE 'werbot\\_%'").Scan(&roles))
	if roles == 0 {
		t.Log("the cluster has no werbot_* roles: the role-guard branch is not exercised")
	}

	require.NoError(t, db.Migrate(ctx, sqlDB, migrations.FS))
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)
	_, err = p.DownTo(ctx, 999)
	require.NoError(t, err)
	assert.False(t, tableExists(t, sqlDB, "app_session"))
}
