package migrations_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

func monthNow() string { return time.Now().UTC().Format("200601") }

// inOrg runs sql with args in dbx.InOrg(org, user) and returns the rows it
// touched (a SELECT count(*) returns the count).
func (d rlsDB) inOrg(t *testing.T, org, user uuid.UUID, sql string, args ...any) (int64, error) {
	t.Helper()
	var n int64
	err := dbx.InOrg(t.Context(), d.login, org, user, func(tx pgx.Tx) error {
		tag, err := tx.Exec(t.Context(), sql, args...)
		n = tag.RowsAffected()
		return err
	})
	return n, err
}

func (d rlsDB) countInOrg(t *testing.T, org, user uuid.UUID, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, dbx.InOrg(t.Context(), d.login, org, user, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), sql, args...).Scan(&n)
	}))
	return n
}

// TestEmptyContextReturnsNoRows: werbot_app without an organization sees no
// row of any organization table and writes none (42501).
func TestEmptyContextReturnsNoRows(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	dbtest.NewTenant(t, d.login, "b")
	rows, err := sys.Query(t.Context(), `SELECT c.oid::regclass::text FROM pg_class c JOIN pg_policy p ON p.polrelid = c.oid AND p.polname = 'org_isolation'
		WHERE c.relnamespace = 'public'::regnamespace ORDER BY 1`)
	require.NoError(t, err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.NotEmpty(t, tables)
	seeded := 0
	for _, tbl := range tables {
		ident := pgx.Identifier{tbl}.Sanitize()
		seeded += one[int](t, sys, "SELECT count(*) FROM "+ident)
		assert.Zero(t, one[int](t, d.login, "SELECT count(*) FROM "+ident), tbl)
	}
	assert.Positive(t, seeded, "control: werbot_system sees the tenants' rows")
	assert.Equal(t, 1, one[int](t, sys, "SELECT count(*) FROM resource WHERE id = $1", a.Resource))

	_, err = d.login.Exec(t.Context(), "INSERT INTO resource (org_id, name, type, category, config) VALUES ($1, 'x', 'ssh', 'server', '{}')", a.ID)
	assert.Equal(t, "42501", sqlState(err))
	assert.Contains(t, err.Error(), "new row violates row-level security policy")
}

// TestCopyFromDeniedForApp: COPY FROM into a table with row-level security
// is refused; into an exempt table werbot_app has no write grant.
func TestCopyFromDeniedForApp(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	_, err := sys.CopyFrom(t.Context(), pgx.Identifier{"ip_blocklist"}, []string{"cidr", "source"},
		pgx.CopyFromRows([][]any{{"192.0.2.0/24", "copy"}}))
	require.NoError(t, err, "control: werbot_system copies into the exempt table")

	_, err = d.login.CopyFrom(t.Context(), pgx.Identifier{"resource_label"}, []string{"resource_id", "org_id", "key", "value"},
		pgx.CopyFromRows([][]any{{a.Resource, a.ID, "k", "v"}}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "COPY FROM not supported with row-level security")
	_, err = d.login.CopyFrom(t.Context(), pgx.Identifier{"ip_blocklist"}, []string{"cidr", "source"},
		pgx.CopyFromRows([][]any{{"198.51.100.0/24", "copy"}}))
	assert.Equal(t, "42501", sqlState(err))
	assert.Zero(t, one[int](t, sys, "SELECT count(*) FROM resource_label WHERE key = 'k'"))
}

// TestTruncateDeniedForApp: neither working role may TRUNCATE; rows stay.
func TestTruncateDeniedForApp(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	for _, role := range []string{db.RoleApp, db.RoleSystem} {
		assert.Equal(t, "42501", sqlState(d.as(t, role, "TRUNCATE resource CASCADE")), role)
	}
	assert.Equal(t, 1, one[int](t, sys, "SELECT count(*) FROM resource WHERE id = $1", a.Resource))
}

// TestUserRLSPolicy: a user sees themselves and the members of the current
// organization, never users of another organization, and changes only
// their own row.
func TestUserRLSPolicy(t *testing.T) {
	d := newRLSDB(t)
	a := dbtest.NewTenant(t, d.login, "a")
	b := dbtest.NewTenant(t, d.login, "b")
	const users = "SELECT count(*) FROM users WHERE id = ANY ($1)"
	members := []uuid.UUID{a.Owner, a.Admin, a.Member}
	assert.Equal(t, len(members), d.countInOrg(t, a.ID, a.Member, users, members), "control: the members of A")
	assert.Zero(t, d.countInOrg(t, a.ID, a.Member, users, []uuid.UUID{b.Owner, b.Admin, b.Member}))
	assert.Equal(t, 1, d.countInOrg(t, a.ID, a.Member, "SELECT count(*) FROM user_ssh_key WHERE id = $1", a.SSHKey))
	assert.Zero(t, d.countInOrg(t, a.ID, a.Member, "SELECT count(*) FROM user_ssh_key WHERE id = $1", b.SSHKey))
	assert.Equal(t, len(members), d.countInOrg(t, a.ID, uuid.Nil, users, members), "no user: the members of A (gateway snapshot)")

	n, err := d.inOrg(t, a.ID, a.Member, "UPDATE users SET name = 'x' WHERE id = $1", a.Member)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n, "control: own row")
	for _, other := range []uuid.UUID{a.Admin, b.Member} {
		n, err = d.inOrg(t, a.ID, a.Member, "UPDATE users SET name = 'x' WHERE id = $1", other)
		require.NoError(t, err)
		assert.Zero(t, n)
	}
}

// TestOrganizationPolicy: werbot_app sees and changes only the organization
// of its context and creates none.
func TestOrganizationPolicy(t *testing.T) {
	d := newRLSDB(t)
	a := dbtest.NewTenant(t, d.login, "a")
	b := dbtest.NewTenant(t, d.login, "b")
	assert.Equal(t, 1, d.countInOrg(t, a.ID, a.Owner, "SELECT count(*) FROM organization"))
	assert.Equal(t, 1, d.countInOrg(t, a.ID, a.Owner, "SELECT count(*) FROM organization WHERE id = $1", a.ID))
	n, err := d.inOrg(t, a.ID, a.Owner, "UPDATE organization SET name = name WHERE id = $1", a.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n, "control: own organization")
	n, err = d.inOrg(t, a.ID, a.Owner, "UPDATE organization SET name = 'x' WHERE id = $1", b.ID)
	require.NoError(t, err)
	assert.Zero(t, n)
	_, err = d.inOrg(t, a.ID, a.Owner, "INSERT INTO organization (name) VALUES ('new')")
	assert.Equal(t, "42501", sqlState(err))
}

// TestOneTimeTokenPolicy: werbot_app sees and writes the tokens of its
// organization and the user's own tokens without an organization.
func TestOneTimeTokenPolicy(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	b := dbtest.NewTenant(t, d.login, "b")
	const ins = "INSERT INTO one_time_token (token_hash, kind, org_id, user_id, email, role, expires_at) VALUES (uuid_send(gen_random_uuid()), $1, $2, $3, 'x@example.test', $4, now() + interval '1 hour')"
	exec := func(kind string, org, user any, role any) error {
		_, err := d.inOrg(t, a.ID, a.Owner, ins, kind, org, user, role)
		return err
	}
	require.NoError(t, exec("invite", a.ID, nil, "member"), "control: invitation of A")
	require.NoError(t, exec("account_deletion", nil, a.Owner, nil), "control: own token without an organization")
	assert.Equal(t, "42501", sqlState(exec("invite", b.ID, nil, "member")))
	assert.Equal(t, "42501", sqlState(exec("account_deletion", nil, b.Owner, nil)))

	_, err := sys.Exec(t.Context(), ins, "invite", b.ID, nil, "member")
	require.NoError(t, err)
	_, err = sys.Exec(t.Context(), ins, "password_reset", nil, b.Owner, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, d.countInOrg(t, a.ID, a.Owner, "SELECT count(*) FROM one_time_token"))
	assert.Equal(t, 4, one[int](t, sys, "SELECT count(*) FROM one_time_token"))
}
