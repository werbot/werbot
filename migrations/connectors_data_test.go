package migrations_test

import (
	"context"
	"io/fs"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

// TestTrackAndOrganizationsOnData: a database that ran the migrations of the
// organizations (00760 to 00868) and one that ran those of the connectors (01000 and up)
// both hold data when the other half comes. No row changes in the columns it had, the
// schema is the one of a database migrated in the order of the numbers, the server
// writes on, and a reader sees the rows of its organization only.
func TestTrackAndOrganizationsOnData(t *testing.T) {
	inOrder, _ := dataDB(t, dbtest.Empty(t))
	upTo(t, inOrder, migrations.FS)
	want := schemaOf(t, inOrder)
	require.Greater(t, len(want), 1000, "control")

	for name, c := range map[string]struct {
		first func(version int) bool
		fill  func(t *testing.T, pool *pgxpool.Pool, f dbtest.Fixture)
	}{
		"organizations first": {func(v int) bool { return v < 1000 }, func(t *testing.T, pool *pgxpool.Pool, _ dbtest.Fixture) {
			t.Helper()
			dbtest.NewSupport(t, pool, dbtest.NewTenant(t, pool, "customer"))
		}},
		"connectors first": {func(v int) bool { return v < 760 || v >= 1000 }, trackRows},
	} {
		t.Run(name, func(t *testing.T) {
			owner, rows := dataDB(t, dbtest.Empty(t))
			upTo(t, owner, subset(t, c.first))
			c.fill(t, rows, dbtest.Seed(t, rows))
			columns := columnsOf(t, owner)
			before := storedRows(t, rows, columns)
			require.Greater(t, len(before), 10, "control: tables with rows")

			upTo(t, owner, migrations.FS)
			after := storedRows(t, rows, columns)
			for table, stored := range before {
				assert.Equal(t, stored, after[table], table)
			}
			assert.Equal(t, want, schemaOf(t, owner))

			f := dbtest.Seed(t, rows)
			trackRows(t, rows, f)
			for _, table := range []string{"app_session", "oidc_app_client", "gateway_tls_cert", "saml_idp_key"} {
				assert.Equal(t, 1, seenBy(t, owner, f.OrgID, table), "%s: its organization", table)
				assert.Zero(t, seenBy(t, owner, uuid.New(), table), "%s: another organization", table)
			}
		})
	}
}

// dataDB gives the empty database at url the roles of the server: a pool that migrates
// and one for the rows (rowsPool).
func dataDB(t *testing.T, url string) (owner, rows *pgxpool.Pool) {
	t.Helper()
	owner, err := db.OpenBootstrap(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(owner.Close)
	require.NoError(t, db.EnsureRoles(t.Context(), owner))
	owner.Reset() // the connections from now on run as werbot_owner
	return owner, rowsPool(t, owner)
}

// upTo applies what of files the database does not have yet.
func upTo(t *testing.T, owner *pgxpool.Pool, files fs.FS) {
	t.Helper()
	sqlDB := stdlib.OpenDBFromPool(owner)
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, db.Migrate(t.Context(), sqlDB, files))
}

// texts are the rows of sql, one text column.
func texts(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), sql, args...)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}

// schemaOf is every column, constraint, index, policy, trigger, function and right of
// schema public.
func schemaOf(t *testing.T, owner *pgxpool.Pool) []string {
	t.Helper()
	return texts(t, owner, `
		SELECT concat_ws(' ', 'column', c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, pg_get_expr(d.adbin, d.adrelid)) AS line
		FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v')
		UNION ALL SELECT concat_ws(' ', 'constraint', conrelid::regclass, conname, convalidated, pg_get_constraintdef(oid)) FROM pg_constraint WHERE connamespace = 'public'::regnamespace
		UNION ALL SELECT concat_ws(' ', 'index', indexdef) FROM pg_indexes WHERE schemaname = 'public'
		UNION ALL SELECT concat_ws(' ', 'policy', tablename, policyname, permissive, roles, cmd, qual, with_check) FROM pg_policies WHERE schemaname = 'public'
		UNION ALL SELECT concat_ws(' ', 'trigger', pg_get_triggerdef(oid)) FROM pg_trigger WHERE NOT tgisinternal
		UNION ALL SELECT concat_ws(' ', 'function', pg_get_functiondef(oid), proowner::regrole) FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND prokind = 'f'
		UNION ALL SELECT concat_ws(' ', 'table', c.relname, c.relowner::regrole, c.relrowsecurity, c.relforcerowsecurity,
				(SELECT string_agg(x::text, ',' ORDER BY x::text) FROM unnest(c.relacl) x))
			FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'S', 'v')
		ORDER BY line`)
}

// columnsOf are the columns by table.
func columnsOf(t *testing.T, owner *pgxpool.Pool) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	rows, err := owner.Query(t.Context(), `SELECT c.relname::text, array_agg(a.attname::text)
		FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition AND c.relname <> 'goose_db_version'
		GROUP BY 1`)
	require.NoError(t, err)
	var table string
	var names []string
	_, err = pgx.ForEachRow(rows, []any{&table, &names}, func() error { out[table] = names; return nil })
	require.NoError(t, err)
	return out
}

// storedRows are the rows of each table that has any, with only the given columns.
func storedRows(t *testing.T, rows *pgxpool.Pool, columns map[string][]string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table, names := range columns {
		stored := texts(t, rows, `SELECT (SELECT jsonb_object_agg(key, value) FROM jsonb_each(to_jsonb(x)) WHERE key = ANY($1))::text AS line
			FROM `+pgx.Identifier{table}.Sanitize()+` x ORDER BY line`, names)
		if len(stored) > 0 {
			out[table] = stored
		}
	}
	return out
}

// seenBy counts the rows of table that the server reads for org.
func seenBy(t *testing.T, owner *pgxpool.Pool, org uuid.UUID, table string) (n int) {
	t.Helper()
	tx, err := owner.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SET LOCAL ROLE werbot_app")
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "SELECT set_config('werbot.org_id', $1, true)", org.String())
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&n))
	return n
}

// trackRows are rows of every table and column of the connectors for the fixture f.
func trackRows(t *testing.T, pool *pgxpool.Pool, f dbtest.Fixture) {
	t.Helper()
	parent := f.StartSession(t, pool, f.MemberID)
	userSession, insert := appSessionFixture(t, pool, f)
	require.NoError(t, insert(32, userSession, nil, f.ResourceID))
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE gateway SET apps_domain = 'apps.example.test' WHERE id = $1", []any{f.GatewayID}},
		{`INSERT INTO gateway_tls_cert (gateway_id, org_id, cert_pem, key_ciphertext, key_id, not_after) VALUES ($1, $2, 'c', 'x', 'k', now())`, []any{f.GatewayID, f.OrgID}},
		{`INSERT INTO saml_idp_key (org_id, cert_pem, key_ciphertext, key_id) VALUES ($1, 'c', 'x', 'k')`, []any{f.OrgID}},
		{`INSERT INTO oidc_app_client (org_id, resource_id, client_id, secret_ciphertext, key_id, redirect_uris)
			VALUES ($1, $2, $3, 'x', 'k', '{https://app.example.test/cb}')`, []any{f.OrgID, f.ResourceID, uuid.NewString()}},
		{`INSERT INTO oauth_auth_request (client_id, client_kind, redirect_uri, code_challenge, scopes, nonce, expires_at)
			VALUES ('app', 'app', 'https://app.example.test/cb', 'x', '{openid}', 'n', now() + interval '1 hour')`, nil},
		{`INSERT INTO command_rule (org_id, name, effect, classes, subjects, resource_selector) VALUES ($1, 'admin', 'deny', '{admin}', '{}', '{}')`, []any{f.OrgID}},
		{`INSERT INTO resource_health (resource_id, gateway_instance_id, org_id, ok, checked_at, warnings, version)
			VALUES ($1, $2, $3, true, now(), '{legacy_token}', 'v1.36.1')`, []any{f.ResourceID, f.InstanceID, f.OrgID}},
		{`INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, kind, front, parent_id)
			VALUES ($1, $2, $3, $4, $5, '10.0.0.1', 'http', 'https', $6)`, []any{f.OrgID, f.MemberID, f.ResourceID, f.GatewayID, f.InstanceID, parent}},
	} {
		_, err := pool.Exec(t.Context(), q.sql, q.args...)
		require.NoError(t, err, q.sql)
	}
}
