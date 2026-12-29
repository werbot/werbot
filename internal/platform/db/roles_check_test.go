package db_test

import (
	"crypto/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// standIn creates a NOLOGIN role for one test: the shared werbot roles are
// never altered by a test, so the rejection cases run on stand-ins.
func standIn(t *testing.T, tag string) string {
	t.Helper()
	name := "r_" + tag + "_" + strings.ToLower(rand.Text())
	dbtest.Exec(t, "CREATE ROLE "+name+" NOLOGIN")
	t.Cleanup(func() { dbtest.Exec(t, "DROP ROLE "+name) })
	return name
}

// CheckRoles refuses an app or system role that is a member of the owner
// role or of each other, an inheriting login membership, a login-capable role, a missing
// role and missing schema grants; the stand-in setup passes first.
func TestCheckRolesRejects(t *testing.T) {
	owner, app, system := standIn(t, "o"), standIn(t, "a"), standIn(t, "s")
	names := []string{owner, app, system}
	user, dbName, url := loginDB(t, "")
	dbtest.Exec(t, "GRANT "+owner+", "+app+", "+system+" TO "+user+" WITH INHERIT FALSE, SET TRUE")
	dbtest.ExecIn(t, dbName, "GRANT USAGE, CREATE ON SCHEMA public TO "+owner, "GRANT USAGE ON SCHEMA public TO "+app+", "+system)
	pool := openPool(t, url)
	require.NoError(t, db.CheckRolesFor(t.Context(), pool, names), "control: stand-ins set up like RolesSQL")

	cases := []struct {
		name, apply, undo, reason string
		names                     []string
	}{
		{"app member of owner", "GRANT " + owner + " TO " + app, "REVOKE " + owner + " FROM " + app,
			app + " must not be a member of " + owner, names},
		{"system member of owner", "GRANT " + owner + " TO " + system, "REVOKE " + owner + " FROM " + system,
			system + " must not be a member of " + owner, names},
		{"app member of system", "GRANT " + system + " TO " + app, "REVOKE " + system + " FROM " + app,
			app + " must not be a member of " + system, names},
		{"system member of app", "GRANT " + app + " TO " + system, "REVOKE " + app + " FROM " + system,
			system + " must not be a member of " + app, names},
		{"inheriting membership", "GRANT " + app + " TO " + user + " WITH INHERIT TRUE", "GRANT " + app + " TO " + user + " WITH INHERIT FALSE",
			"membership must be NOINHERIT", names},
		{"login role", "ALTER ROLE " + system + " LOGIN", "ALTER ROLE " + system + " NOLOGIN",
			system + " must be NOLOGIN NOSUPERUSER NOBYPASSRLS", names},
		{"no SET", "GRANT " + app + " TO " + user + " WITH SET FALSE", "GRANT " + app + " TO " + user + " WITH SET TRUE",
			user + " may not SET ROLE " + app, names},
		{"missing role", "SELECT 1", "SELECT 1", owner + "_x missing", []string{owner + "_x", app, system}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dbtest.Exec(t, c.apply)
			err := db.CheckRolesFor(t.Context(), pool, c.names)
			dbtest.Exec(t, c.undo)
			require.ErrorIs(t, err, db.ErrRolesMissing)
			assert.Contains(t, err.Error(), c.reason)
			require.NoError(t, db.CheckRolesFor(t.Context(), pool, names), "restored")
		})
	}
	dbtest.ExecIn(t, dbName, "REVOKE CREATE ON SCHEMA public FROM "+owner)
	err := db.CheckRolesFor(t.Context(), pool, names)
	require.ErrorIs(t, err, db.ErrRolesMissing)
	assert.Contains(t, err.Error(), owner+" lacks USAGE, CREATE on schema public")
}

func TestCheckVersion(t *testing.T) {
	for num, version := range map[int]string{180006: "18.6", 180000: "18.0", 170009: "17.9"} {
		assert.EqualError(t, db.CheckVersion(num), "PostgreSQL "+version+" is too old: Werbot needs 18.7 or newer (CVE-2026-120154); "+
			"update PostgreSQL to the newest 18.x, with the compose files of Werbot by \"docker compose pull postgres\" and \"docker compose up -d --wait\"")
	}
	assert.NoError(t, db.CheckVersion(180007))
	assert.NoError(t, db.CheckVersion(190000))
}
