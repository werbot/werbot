package app

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// reportVersion makes the PostgreSQL of dbName answer num as its
// server_version_num: a function in front of pg_catalog in the search path.
func reportVersion(t *testing.T, dbName, num string) {
	t.Helper()
	dbtest.ExecIn(t, dbName,
		"CREATE SCHEMA IF NOT EXISTS stand_in",
		"GRANT USAGE ON SCHEMA stand_in TO PUBLIC",
		`CREATE OR REPLACE FUNCTION stand_in.current_setting(text) RETURNS text LANGUAGE sql AS
			$$SELECT CASE $1 WHEN 'server_version_num' THEN '`+num+`' ELSE pg_catalog.current_setting($1) END$$`,
		"ALTER DATABASE "+dbName+" SET search_path = stand_in, pg_catalog, public")
}

// TestMigrateOldPostgres: below 18.7 the server, migrate and migrate --check
// stop with the version, also for a login without the database roles, and
// leave the database as it is. From 18.7 on the roles are the next question.
func TestMigrateOldPostgres(t *testing.T) {
	user, password := dbtest.Role(t, "")
	dbName, url := dbtest.Database(t, user, password)
	vars := migrateVars(url)
	starts := map[string]func() (string, error){
		"server": func() (string, error) {
			return "", Run(t.Context(), []string{"server"}, env(vars), io.Discard)
		},
		"migrate": func() (string, error) {
			out, errOut, err := runMigrate(t, vars)
			return out + errOut, err
		},
		"migrate --check": func() (string, error) {
			out, errOut, err := runMigrate(t, vars, "--check")
			return out + errOut, err
		},
	}

	for num, version := range map[string]string{"180006": "18.6", "170009": "17.9"} {
		reportVersion(t, dbName, num)
		before := schemaOf(t, url)
		for name, start := range starts {
			t.Run(name+" on "+version, func(t *testing.T) {
				out, err := start()
				require.ErrorContains(t, err, "PostgreSQL "+version+" is too old: Werbot needs 18.7 or newer (CVE-2026-120154)")
				require.NotErrorIs(t, err, db.ErrRolesMissing)
				var ec interface{ ExitCode() int }
				assert.NotErrorAs(t, err, &ec, "exit 1")
				assert.Empty(t, out, "no SQL for the roles")
				assert.Equal(t, before, schemaOf(t, url), "nothing written")
			})
		}
	}

	reportVersion(t, dbName, "180007")
	for name, start := range starts {
		_, err := start()
		require.ErrorIs(t, err, db.ErrRolesMissing, "%s on 18.7", name)
	}

	dbtest.ExecIn(t, dbName, "ALTER DATABASE "+dbName+" RESET search_path", "DROP SCHEMA stand_in CASCADE")
	dbtest.RolesIn(t, dbName, user)
	_, _, err := runMigrate(t, vars)
	require.NoError(t, err, "the version of the test database is new enough")
}
