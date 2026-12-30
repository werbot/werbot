package db_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// The roles are cluster-wide and shared by every test database: these tests
// create them through RolesSQL only, never drop or alter them, and work on
// their own login roles and databases.

// loginDB creates a login role with attrs and an empty database it owns.
func loginDB(t *testing.T, attrs string) (user, dbName, url string) {
	t.Helper()
	user, password := dbtest.Role(t, attrs)
	dbName, url = dbtest.Database(t, user, password)
	return user, dbName, url
}

// member makes user a member of the three roles as a DBA would, creating the
// roles first if this cluster has none (RolesSQL, run in database dbName).
func member(t *testing.T, user, dbName string) {
	t.Helper()
	dbtest.RolesIn(t, dbName, user)
}

func openPool(t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func queryOne[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, pool.QueryRow(context.Background(), sql, args...).Scan(&v))
	return v
}

func TestErrRolesMissingText(t *testing.T) {
	assert.EqualError(t, db.ErrRolesMissing, `database roles missing: run "werbot-server migrate --print-roles-sql"`)
}

func TestRolesSQLIdempotent(t *testing.T) {
	user, dbName, url := loginDB(t, "")
	member(t, user, dbName)
	member(t, user, dbName)
	pool := openPool(t, url)

	for _, r := range []string{db.RoleOwner, db.RoleApp, db.RoleSystem} {
		var login, super, bypass bool
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT rolcanlogin, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = $1", r).Scan(&login, &super, &bypass))
		assert.False(t, login || super || bypass, "%s is NOLOGIN NOSUPERUSER NOBYPASSRLS", r)
		var inherit, set, admin bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT m.inherit_option, m.set_option, m.admin_option
			FROM pg_auth_members m WHERE m.roleid = $1::regrole AND m.member = $2::regrole`, r, user).Scan(&inherit, &set, &admin))
		assert.Equal(t, [3]bool{false, true, false}, [3]bool{inherit, set, admin}, "%s: INHERIT FALSE, SET TRUE", r)
	}
	assert.False(t, queryOne[bool](t, pool, "SELECT pg_has_role('werbot_app', 'werbot_owner', 'MEMBER')"))
	assert.False(t, queryOne[bool](t, pool, "SELECT pg_has_role('werbot_system', 'werbot_owner', 'MEMBER')"))
	assert.True(t, queryOne[bool](t, pool, "SELECT has_schema_privilege('werbot_owner', 'public', 'USAGE') AND has_schema_privilege('werbot_owner', 'public', 'CREATE')"))

	// A login name with a quote is quoted, not cut.
	odd := `r_q"` + strings.ToLower(user[2:])
	dbtest.Exec(t, "CREATE ROLE "+pgx.Identifier{odd}.Sanitize())
	t.Cleanup(func() { dbtest.Exec(t, "DROP ROLE "+pgx.Identifier{odd}.Sanitize()) })
	assert.Contains(t, db.RolesSQL(odd), `TO "r_q""`)
	member(t, odd, dbName)
	assert.True(t, queryOne[bool](t, pool, "SELECT pg_has_role($1, 'werbot_app', 'SET')", odd))
}

// A login with CREATEROLE and ADMIN on the roles (as their creator has):
// EnsureRoles gives it the membership and the schema grants; a second run
// changes nothing.
func TestEnsureRolesWithCreateRole(t *testing.T) {
	user, dbName, url := loginDB(t, "CREATEROLE")
	other, _ := dbtest.Role(t, "")
	member(t, other, dbName) // only makes sure the roles exist
	dbtest.Exec(t, "GRANT werbot_owner, werbot_app, werbot_system TO "+user+" WITH ADMIN TRUE, INHERIT FALSE, SET FALSE")
	pool := openPool(t, url)
	require.False(t, queryOne[bool](t, pool, "SELECT pg_has_role('werbot_owner', 'SET')"), "control: no SET before")

	require.NoError(t, db.EnsureRoles(t.Context(), pool))
	assert.True(t, queryOne[bool](t, pool, "SELECT pg_has_role('werbot_owner', 'SET') AND pg_has_role('werbot_system', 'SET')"))
	assert.False(t, queryOne[bool](t, pool, "SELECT pg_has_role('werbot_owner', 'USAGE')"), "no inherited privileges")
	assert.True(t, queryOne[bool](t, pool, "SELECT has_schema_privilege('werbot_owner', 'public', 'CREATE')"))
	require.NoError(t, db.CheckRoles(t.Context(), pool))

	const members = "SELECT count(*) FROM pg_auth_members WHERE member = session_user::regrole"
	n := queryOne[int](t, pool, members)
	require.NoError(t, db.EnsureRoles(t.Context(), pool))
	assert.Equal(t, n, queryOne[int](t, pool, members), "a second run grants nothing")
}
