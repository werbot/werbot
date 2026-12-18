package migrations_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// rlsDB is a migrated test database: login is the dbtest pool (a member of
// the roles that holds no table privilege itself), owner a db.OpenBootstrap
// pool running as werbot_owner for DDL.
type rlsDB struct{ login, owner *pgxpool.Pool }

func newRLSDB(t *testing.T) rlsDB {
	t.Helper()
	login, url := dbtest.New(t)
	owner, err := db.OpenBootstrap(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(owner.Close)
	return rlsDB{login: login, owner: owner}
}

// as runs sql in one transaction as role (SET LOCAL ROLE).
func (d rlsDB) as(t *testing.T, role, sql string, args ...any) error {
	t.Helper()
	return pgx.BeginFunc(t.Context(), d.login, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "SET LOCAL ROLE "+role); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), sql, args...)
		return err
	})
}

func (d rlsDB) ddl(t *testing.T, sql string) {
	t.Helper()
	_, err := d.owner.Exec(t.Context(), sql)
	require.NoError(t, err)
}

func one[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, pool.QueryRow(t.Context(), sql, args...).Scan(&v))
	return v
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// allPrivileges is true when role holds every privilege of privs on rel
// (has_table_privilege with a list is true for any one of them).
const allPrivileges = `SELECT bool_and(has_table_privilege($1, $2, p)) FROM unnest($3::text[]) p`

// TestGrantsAfter00760: werbot_app and werbot_system get SELECT, INSERT,
// UPDATE, DELETE on every table and USAGE, SELECT on sequences, also on what
// werbot_owner creates later; TRUNCATE nobody but the owner.
func TestGrantsAfter00760(t *testing.T) {
	d := newRLSDB(t)
	d.ddl(t, "CREATE TABLE g760 (id bigserial PRIMARY KEY)")
	dml := []string{"SELECT", "INSERT", "UPDATE", "DELETE"}
	for _, role := range []string{db.RoleApp, db.RoleSystem} {
		for _, rel := range []string{"resource", "audit_event", "river_job", "g760"} {
			assert.True(t, one[bool](t, d.login, allPrivileges, role, rel, dml), "%s DML on %s", role, rel)
			assert.False(t, one[bool](t, d.login, "SELECT has_table_privilege($1, $2, 'TRUNCATE')", role, rel), "%s TRUNCATE %s", role, rel)
		}
		for _, seq := range []string{"river_job_id_seq", "g760_id_seq"} {
			assert.True(t, one[bool](t, d.login, "SELECT has_sequence_privilege($1, $2, 'USAGE') AND has_sequence_privilege($1, $2, 'SELECT')", role, seq), "%s on %s", role, seq)
		}
	}
	require.NoError(t, d.as(t, db.RoleApp, "SELECT count(*) FROM resource"), "control: werbot_app reads")
	require.NoError(t, d.as(t, db.RoleApp, "INSERT INTO g760 DEFAULT VALUES"), "control: werbot_app writes a later table")
	assert.Equal(t, "42501", sqlState(d.as(t, db.RoleApp, "TRUNCATE resource")))
	assert.Equal(t, "42501", sqlState(d.as(t, db.RoleSystem, "TRUNCATE g760")))
	assert.Equal(t, 1, one[int](t, d.owner, "SELECT count(*) FROM g760"), "the row survives the refused TRUNCATE")
	assert.Equal(t, "42501", sqlState(d.as(t, db.RoleApp, "CREATE TABLE g760b (x int)")), "no DDL for werbot_app")
}

// TestRLSHelperFunctions: werbot_org_rls, werbot_user_rls, werbot_system_rls
// put RLS, FORCE and their policies on a table; werbot_rls_off removes them;
// werbot_app may not call them.
func TestRLSHelperFunctions(t *testing.T) {
	d := newRLSDB(t)
	d.ddl(t, `CREATE TABLE h_org (org_id uuid); CREATE TABLE h_user (user_id uuid); CREATE TABLE h_sys (x int);
		SELECT werbot_org_rls('h_org'), werbot_user_rls('h_user'), werbot_system_rls('h_sys')`)
	const policies = `SELECT string_agg(polname, ',' ORDER BY polname) FROM pg_policy WHERE polrelid = $1::regclass`
	const forced = `SELECT relrowsecurity AND relforcerowsecurity FROM pg_class WHERE oid = $1::regclass`
	for rel, want := range map[string]string{"h_org": "org_isolation,system_all", "h_user": "system_all,user_read,user_write", "h_sys": "system_all"} {
		assert.Equal(t, want, one[string](t, d.login, policies, rel), rel)
		assert.True(t, one[bool](t, d.login, forced, rel), rel)
	}
	assert.Contains(t, one[string](t, d.login,
		"SELECT pg_get_expr(polqual, polrelid) FROM pg_policy WHERE polrelid = 'h_user'::regclass AND polname = 'user_read'"),
		"m.user_id = h_user.user_id", "the membership subquery names the outer column by its table")

	a, b := "0190a000-0000-7000-8000-00000000000a", "0190a000-0000-7000-8000-00000000000b"
	require.NoError(t, d.as(t, db.RoleSystem, "INSERT INTO h_org VALUES ($1), ($2)", a, b))
	visible := func(org string) int {
		var n int
		require.NoError(t, pgx.BeginFunc(t.Context(), d.login, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), "SET LOCAL ROLE werbot_app; SELECT set_config('werbot.org_id', '"+org+"', true)"); err != nil {
				return err
			}
			return tx.QueryRow(t.Context(), "SELECT count(*) FROM h_org").Scan(&n)
		}))
		return n
	}
	assert.Equal(t, 1, visible(a), "control: the organization sees its row")
	assert.Equal(t, 0, visible(""), "no organization: no rows")
	assert.Equal(t, "42501", sqlState(d.as(t, db.RoleApp, "INSERT INTO h_org VALUES ($1)", b)), "no organization: no write")

	assert.Equal(t, "42501", sqlState(d.as(t, db.RoleApp, "SELECT werbot_org_rls('h_sys')")))
	d.ddl(t, "SELECT werbot_rls_off('h_org')")
	assert.Zero(t, one[int](t, d.login, "SELECT count(*) FROM pg_policy WHERE polrelid = 'h_org'::regclass"))
	assert.False(t, one[bool](t, d.login, "SELECT relrowsecurity OR relforcerowsecurity FROM pg_class WHERE oid = 'h_org'::regclass"))
}
