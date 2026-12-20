package migrations_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// columns43 counts the columns the stage adds to existing tables.
const columns43 = `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND (table_name, column_name) IN
	(('users', 'instance_admin'), ('installation', 'org_creation'), ('org_setting', 'sso_enforced'),
	 ('oauth_auth_request', 'org_hint'), ('oauth_device_code', 'org_hint'))`

// TestMigration00780: the enabled owners of the only organization become
// instance admins, nobody else; with several organizations nobody does. New
// users are no instance admins, org_creation starts as admins and takes
// known values only; down drops both columns.
func TestMigration00780(t *testing.T) {
	for name, tc := range map[string]struct {
		orgs int
		want bool // the enabled owners become instance admins
	}{
		"one organization":  {orgs: 1, want: true},
		"two organizations": {orgs: 2},
	} {
		t.Run(name, func(t *testing.T) {
			owner := ownerDB(t)
			pool := rowsPool(t, owner)
			pr := provider22(t, owner)
			_, err := pr.DownTo(t.Context(), 762)
			require.NoError(t, err)
			require.Zero(t, count22(t, pool, columns43))
			want := []uuid.UUID{}
			for range tc.orgs {
				f := dbtest.Seed(t, pool) // with an admin and members
				second := dbtest.User(t, pool, f.OrgID, principal.RoleOwner)
				disabled := dbtest.User(t, pool, f.OrgID, principal.RoleOwner)
				_, err = pool.Exec(t.Context(), "UPDATE membership SET disabled_at = now(), disabled_reason = 'manual' WHERE user_id = $1", disabled)
				require.NoError(t, err)
				if tc.want {
					want = append(want, f.OwnerID, second)
				}
			}

			_, err = pr.UpTo(t.Context(), 780)
			require.NoError(t, err)
			const admins = "SELECT coalesce(array_agg(id), '{}') FROM users WHERE instance_admin"
			assert.ElementsMatch(t, want, one[[]uuid.UUID](t, pool, admins))
			dbtest.User(t, pool, dbtest.Org(t, pool), principal.RoleOwner)
			assert.Len(t, one[[]uuid.UUID](t, pool, admins), len(want), "a new owner is no instance admin")

			assert.Equal(t, "admins", one[string](t, pool, "SELECT org_creation FROM installation"))
			_, err = pool.Exec(t.Context(), "UPDATE installation SET org_creation = 'users'")
			require.NoError(t, err, "control")
			_, err = pool.Exec(t.Context(), "UPDATE installation SET org_creation = 'all'")
			assert.Equal(t, "23514", sqlState(err))

			_, err = pr.DownTo(t.Context(), 762)
			require.NoError(t, err)
			assert.Zero(t, count22(t, pool, columns43))
		})
	}
}

// TestInstanceAdminNotWritableByApp: werbot_app changes its own users row but
// not instance_admin, and inserts no user; werbot_system does both. Every
// other column is granted by name, so a migration that adds a column to users
// decides here. Down gives the table-level grants back, up takes them again.
func TestInstanceAdminNotWritableByApp(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	n, err := d.inOrg(t, a.ID, a.Owner, "UPDATE users SET name = 'x' WHERE id = $1", a.Owner)
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "control: own name")
	_, err = d.inOrg(t, a.ID, a.Owner, "UPDATE users SET instance_admin = true WHERE id = $1", a.Owner)
	assert.Equal(t, "42501", sqlState(err))
	const flag = "SELECT instance_admin FROM users WHERE id = $1"
	assert.False(t, one[bool](t, sys, flag, a.Owner))
	_, err = sys.Exec(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1", a.Owner)
	require.NoError(t, err, "control: werbot_system")
	assert.True(t, one[bool](t, sys, flag, a.Owner))

	const denied = `SELECT array_agg(attname::text) FROM pg_attribute WHERE attrelid = 'users'::regclass AND attnum > 0
		AND NOT attisdropped AND NOT has_column_privilege('werbot_app', attrelid, attnum, 'UPDATE')`
	assert.Equal(t, []string{"instance_admin"}, one[[]string](t, d.login, denied))
	assert.False(t, one[bool](t, d.login, "SELECT has_any_column_privilege('werbot_app', 'users', 'INSERT')"))

	const tableGrants = `SELECT has_table_privilege('werbot_app', 'users', 'INSERT') AND has_table_privilege('werbot_app', 'users', 'UPDATE')`
	pr := provider22(t, d.owner)
	_, err = pr.DownTo(t.Context(), 762)
	require.NoError(t, err)
	assert.True(t, one[bool](t, d.login, tableGrants))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"instance_admin"}, one[[]string](t, d.login, denied))
	assert.False(t, one[bool](t, d.login, "SELECT has_any_column_privilege('werbot_app', 'users', 'INSERT')"))
}

// TestMigration00781: a domain is lower case, its token 43 characters, and
// an organization lists it once; several organizations may claim a domain,
// one holds it verified. The job's check times start empty (missing_since is
// the start of a row of misses) and the due index serves its order. An
// organization sees and writes only its own domains, and its deletion takes
// them along; down drops the table.
func TestMigration00781(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a, b := dbtest.NewTenant(t, d.login, "a"), dbtest.NewTenant(t, d.login, "b")
	const insert = "INSERT INTO org_domain (org_id, domain, token) VALUES ($1, $2, $3)"
	const verify = "UPDATE org_domain SET verified_at = now() WHERE org_id = $1 AND domain = 'acme.example.test'"
	const verified = "SELECT count(*) FROM org_domain WHERE org_id = $1 AND domain = 'acme.example.test' AND verified_at IS NOT NULL"
	token := strings.Repeat("t", 43)
	sysExec := func(sql string, args ...any) error {
		_, err := sys.Exec(t.Context(), sql, args...)
		return err
	}

	require.NoError(t, sysExec(insert, a.ID, "acme.example.test", token), "control")
	for _, bad := range [][2]string{{"Other.example.test", token}, {"ab", token}, {strings.Repeat("a", 254), token}, {"other.example.test", token[1:]}} {
		assert.Equal(t, "23514", sqlState(sysExec(insert, a.ID, bad[0], bad[1])), "%v", bad)
	}
	assert.Equal(t, "23505", sqlState(sysExec(insert, a.ID, "acme.example.test", token)))
	const times = "SELECT checked_at IS NULL AND missing_since IS NULL FROM org_domain WHERE org_id = $1 AND domain = 'acme.example.test'"
	assert.True(t, one[bool](t, sys, times, a.ID), "a new domain has no check yet")
	assert.Equal(t, "YES", one[string](t, sys, "SELECT is_nullable FROM information_schema.columns WHERE table_name = 'org_domain' AND column_name = 'missing_since'"))
	assert.Contains(t, one[string](t, sys, "SELECT indexdef FROM pg_indexes WHERE indexname = 'org_domain_due_idx'"), "(checked_at NULLS FIRST, id)")

	require.NoError(t, sysExec(insert, b.ID, "acme.example.test", token), "both organizations claim the domain")
	require.NoError(t, sysExec(verify, a.ID))
	assert.Equal(t, "23505", sqlState(sysExec(verify, b.ID)), "one verified owner")
	assert.Zero(t, one[int](t, sys, verified, b.ID))
	require.NoError(t, sysExec("UPDATE org_domain SET verified_at = NULL WHERE org_id = $1", a.ID))
	require.NoError(t, sysExec(verify, b.ID), "free again once A lost it")

	for _, sql := range []string{"UPDATE org_domain SET verified_at = NULL WHERE id = $1", "UPDATE org_domain SET missing_since = now() WHERE id = $1",
		"DELETE FROM org_domain WHERE id = $1"} {
		n, err := d.inOrg(t, a.ID, a.Owner, sql, b.DomainID)
		require.NoError(t, err)
		assert.Zero(t, n, sql)
	}
	_, err := d.inOrg(t, a.ID, a.Owner, insert, a.ID, "own.example.test", token)
	require.NoError(t, err, "control: own domain")
	n, err := d.inOrg(t, a.ID, a.Owner, "UPDATE org_domain SET missing_since = now() WHERE domain = 'own.example.test'")
	require.NoError(t, err)
	assert.EqualValues(t, 1, n, "control: own row")
	_, err = d.inOrg(t, a.ID, a.Owner, insert, b.ID, "foreign.example.test", token)
	assert.Equal(t, "42501", sqlState(err))
	_, err = d.inOrg(t, a.ID, a.Owner, "UPDATE org_domain SET org_id = $1 WHERE id = $2", b.ID, a.DomainID)
	assert.Equal(t, "42501", sqlState(err))

	require.NoError(t, sysExec("DELETE FROM organization WHERE id = $1", a.ID))
	assert.Zero(t, one[int](t, sys, "SELECT count(*) FROM org_domain WHERE org_id = $1", a.ID))
	assert.Equal(t, 1, one[int](t, sys, verified, b.ID), "B keeps its domain")

	pr := provider22(t, d.owner)
	_, err = pr.DownTo(t.Context(), 780)
	require.NoError(t, err)
	assert.False(t, exists(t, d, "org_domain"))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Empty(t, catalogProblems(t, sys))
}

// TestMigration00782: existing settings do not enforce SSO and existing OAuth
// requests carry no organization hint; a hint has at most 128 bytes; down
// drops the columns.
func TestMigration00782(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	pr := provider22(t, owner)
	_, err := pr.DownTo(t.Context(), 781)
	require.NoError(t, err)
	org := dbtest.Org(t, pool)
	for _, sql := range []string{
		"INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, org_id, expires_at) VALUES ('c', 'http://127.0.0.1/cb', 'x', '{}', $1, now() + interval '1 hour')",
		"INSERT INTO oauth_device_code (device_code_hash, user_code, client_id, scopes, org_id, expires_at) VALUES ('\\x00', 'u', 'c', '{}', $1, now() + interval '1 hour')",
	} {
		_, err = pool.Exec(t.Context(), sql, org)
		require.NoError(t, err)
	}

	_, err = pr.UpTo(t.Context(), 782)
	require.NoError(t, err)
	assert.False(t, one[bool](t, pool, "SELECT sso_enforced FROM org_setting WHERE org_id = $1", org))
	for _, tbl := range []string{"oauth_auth_request", "oauth_device_code"} {
		assert.Empty(t, one[string](t, pool, "SELECT org_hint FROM "+tbl), tbl)
		_, err = pool.Exec(t.Context(), "UPDATE "+tbl+" SET org_hint = $1", strings.Repeat("é", 64))
		require.NoError(t, err, "control: 128 bytes in %s", tbl)
		_, err = pool.Exec(t.Context(), "UPDATE "+tbl+" SET org_hint = $1", strings.Repeat("é", 64)+"x")
		assert.Equal(t, "23514", sqlState(err), tbl)
	}

	_, err = pr.DownTo(t.Context(), 762)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, columns43))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 5, count22(t, pool, columns43))
}

// TestMigration00783: open sessions, pending sign-ins and stored SSH keys are
// not bound to an organization; a row written without idp_bound is. A bound key
// goes with its organization. Down drops the columns with every bound row, so
// that no later up finds them free, and keeps the others and agent profiles.
func TestMigration00783(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	pr := provider22(t, owner)
	_, err := pr.DownTo(t.Context(), 782)
	require.NoError(t, err)
	org, other := dbtest.Org(t, pool), dbtest.Org(t, pool)
	user := dbtest.User(t, pool, org, principal.RoleOwner)
	const hash = "uuid_send(gen_random_uuid())"
	inserts := map[string]string{
		"user_session": "INSERT INTO user_session (token_hash, org_id, user_id, expires_at) VALUES (" + hash + ", $1, $2, now() + interval '1 day')",
		"cli_session": `INSERT INTO cli_session (refresh_hash, org_id, user_id, client_id, expires_at, absolute_expires_at)
			VALUES (` + hash + `, $1, $2, 'werbot-cli', now() + interval '1 day', now() + interval '1 day')`,
		"oauth_auth_request": `INSERT INTO oauth_auth_request (org_id, user_id, client_id, redirect_uri, code_challenge, scopes, expires_at)
			VALUES ($1, $2, 'c', 'http://127.0.0.1/cb', 'x', '{}', now() + interval '1 hour')`,
		"oauth_device_code": `INSERT INTO oauth_device_code (device_code_hash, org_id, user_id, user_code, client_id, scopes, expires_at)
			VALUES (` + hash + `, $1, $2, gen_random_uuid()::text, 'c', '{}', now() + interval '1 hour')`,
	}
	insert := func(tbl string) {
		t.Helper()
		_, err := pool.Exec(t.Context(), inserts[tbl], org, user)
		require.NoError(t, err, tbl)
	}
	for tbl := range inserts {
		insert(tbl)
	}
	_, err = pool.Exec(t.Context(), "INSERT INTO user_ssh_key (user_id, name, public_key, fingerprint_sha256) VALUES ($1, 'old', 'k', 'f1')", user)
	require.NoError(t, err)

	_, err = pr.UpTo(t.Context(), 783)
	require.NoError(t, err)
	for tbl := range inserts {
		assert.Equal(t, []bool{false}, one[[]bool](t, pool, "SELECT array_agg(idp_bound) FROM "+tbl), "%s: a row from before", tbl)
		insert(tbl)
		assert.Equal(t, []bool{false, true}, one[[]bool](t, pool, "SELECT array_agg(idp_bound ORDER BY idp_bound) FROM "+tbl),
			"%s: a writer that forgets the column", tbl)
	}

	assert.True(t, one[bool](t, pool, "SELECT bound_org_id IS NULL FROM user_ssh_key"))
	const key = "INSERT INTO user_ssh_key (user_id, name, public_key, fingerprint_sha256, bound_org_id) VALUES ($1, 'new', 'k', 'f2', $2)"
	_, err = pool.Exec(t.Context(), key, user, uuid.New())
	assert.Equal(t, "23503", sqlState(err), "no such organization")
	_, err = pool.Exec(t.Context(), key, user, other)
	require.NoError(t, err, "control")
	_, err = pool.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", other)
	require.NoError(t, err)
	assert.Equal(t, "old", one[string](t, pool, "SELECT string_agg(name, ',') FROM user_ssh_key"))

	const columns = `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND column_name IN ('idp_bound', 'bound_org_id')`
	require.Equal(t, 5, count22(t, pool, columns))
	_, err = pool.Exec(t.Context(), key, user, org)
	require.NoError(t, err)
	agent := dbtest.Agent(t, pool, org, user, "ci")
	profile := one[uuid.UUID](t, pool, `INSERT INTO cli_session (refresh_hash, org_id, user_id, agent_id, client_id, expires_at, absolute_expires_at)
		VALUES ('\x01', $1, $2, $3, 'werbot-cli', now(), now()) RETURNING id`, org, user, agent)
	_, err = pool.Exec(t.Context(), `INSERT INTO cli_session (refresh_hash, org_id, user_id, agent_id, client_id, expires_at, absolute_expires_at)
		VALUES ('\x02', $1, $2, $3, 'https://client.example.test/c.json', now(), now())`, org, user, agent)
	require.NoError(t, err, "a bound MCP client session")
	free := map[string][]uuid.UUID{}
	for tbl := range inserts {
		free[tbl] = one[[]uuid.UUID](t, pool, "SELECT array_agg(id) FROM "+tbl+" WHERE NOT idp_bound")
		require.Len(t, free[tbl], 1, "control: %s has a free row and bound ones", tbl)
	}
	free["cli_session"] = append(free["cli_session"], profile)
	_, err = pr.DownTo(t.Context(), 782)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, columns))
	for tbl := range inserts {
		assert.ElementsMatch(t, free[tbl], one[[]uuid.UUID](t, pool, "SELECT array_agg(id) FROM "+tbl), tbl)
	}
	assert.Equal(t, "old", one[string](t, pool, "SELECT string_agg(name, ',') FROM user_ssh_key"))
}
