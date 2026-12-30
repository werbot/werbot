package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/migrations"
)

// TestSystemOnlyTables: pre-session OAuth rows and host renewal nonces are
// invisible and unwritable for werbot_app, even with an organization.
func TestSystemOnlyTables(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	inserts := map[string]string{
		"oauth_auth_request": "INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, org_id, expires_at) VALUES ('c', 'http://127.0.0.1/cb', 'x', '{}', $1, now() + interval '1 hour')",
		"oauth_device_code":  "INSERT INTO oauth_device_code (device_code_hash, user_code, client_id, scopes, org_id, expires_at) VALUES (uuid_send(gen_random_uuid()), gen_random_uuid()::text, 'c', '{}', $1, now() + interval '1 hour')",
		"host_renew_nonce":   "INSERT INTO host_renew_nonce (host_id, nonce, expires_at) SELECT id, uuid_send(gen_random_uuid()), now() + interval '1 hour' FROM ssh_host WHERE org_id = $1",
	}
	for tbl, ins := range inserts {
		_, err := sys.Exec(t.Context(), ins, a.ID)
		require.NoError(t, err, "control: werbot_system writes %s", tbl)
		require.Equal(t, 1, one[int](t, sys, "SELECT count(*) FROM "+tbl), tbl)
		assert.Zero(t, d.countInOrg(t, a.ID, a.Owner, "SELECT count(*) FROM "+tbl), tbl)
		_, err = d.inOrg(t, a.ID, a.Owner, ins, a.ID)
		assert.Equal(t, "42501", sqlState(err), tbl)
	}
}

// TestExemptTablesReadOnlyForApp: installation tables are readable for
// werbot_app and written only by werbot_system; werbot_app writes River.
func TestExemptTablesReadOnlyForApp(t *testing.T) {
	d := newRLSDB(t)
	a := dbtest.NewTenant(t, d.login, "a")
	for _, tbl := range []string{"installation", "license", "geoip_db", "server_instance", "rate_limit"} {
		_, err := d.inOrg(t, a.ID, a.Owner, "SELECT count(*) FROM "+tbl)
		require.NoError(t, err, "control: werbot_app reads %s", tbl)
		_, err = d.inOrg(t, a.ID, a.Owner, "DELETE FROM "+tbl+" WHERE false")
		assert.Equal(t, "42501", sqlState(err), tbl)
	}
	_, err := d.inOrg(t, a.ID, a.Owner, `INSERT INTO river_job (kind, args) VALUES ('rls_probe', '{}')`)
	require.NoError(t, err)
}

// TestAuditEventNullOrgHidden: installation events (org_id NULL) are not
// visible to an organization and cannot be written from one.
func TestAuditEventNullOrgHidden(t *testing.T) {
	d := newRLSDB(t)
	a := dbtest.NewTenant(t, d.login, "a")
	ev := func(org *uuid.UUID) auditlog.Event {
		return auditlog.Event{OrgID: org, ActorKind: "system", Action: "rls.probe"}
	}
	require.NoError(t, dbx.System(t.Context(), d.login, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
		if err := auditlog.Write(t.Context(), tx, ev(nil)); err != nil {
			return err
		}
		return auditlog.Write(t.Context(), tx, ev(&a.ID))
	}))
	const probes = "SELECT count(*) FROM audit_event WHERE action = 'rls.probe'"
	assert.Equal(t, 1, d.countInOrg(t, a.ID, a.Owner, probes))
	assert.Equal(t, 1, d.countInOrg(t, a.ID, a.Owner, probes+" AND org_id = $1", a.ID), "control: own event")
	err := dbx.InOrg(t.Context(), d.login, a.ID, a.Owner, func(tx pgx.Tx) error {
		return auditlog.Write(t.Context(), tx, ev(nil))
	})
	assert.Equal(t, "42501", sqlState(err))
}

// TestPartitionPolicies: a direct read of a monthly partition obeys the
// organization policy of the partition.
func TestPartitionPolicies(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	b := dbtest.NewTenant(t, d.login, "b")
	for _, org := range []uuid.UUID{a.ID, b.ID} {
		_, err := sys.Exec(t.Context(), "INSERT INTO audit_event (org_id, actor_kind, action) VALUES ($1, 'system', 'rls.part')", org)
		require.NoError(t, err)
	}
	part := pgx.Identifier{"audit_event_" + monthNow()}.Sanitize()
	require.Equal(t, 2, one[int](t, sys, "SELECT count(*) FROM "+part+" WHERE action = 'rls.part'"), "control: both rows in the partition")
	assert.Equal(t, 1, d.countInOrg(t, a.ID, a.Owner, "SELECT count(*) FROM "+part+" WHERE action = 'rls.part'"))
	assert.Zero(t, d.countInOrg(t, a.ID, a.Owner, "SELECT count(*) FROM "+part+" WHERE org_id = $1", b.ID))
}

// TestRLSPoliciesDown: Down of 00761 leaves no core policy and no core
// row-level security, keeps what a module put on its ee_* table and gives
// werbot_app its writes back on every table (the 00760 state); Up restores
// the catalog.
func TestRLSPoliciesDown(t *testing.T) {
	d := newRLSDB(t)
	sqlDB := stdlib.OpenDBFromPool(d.owner)
	t.Cleanup(func() { _ = sqlDB.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)
	d.ddl(t, "CREATE TABLE ee_rls_probe (org_id uuid); SELECT werbot_org_rls('ee_rls_probe')")
	const core = "c.relnamespace = 'public'::regnamespace AND c.relname NOT LIKE 'ee\\_%'"
	const rlsTables = "SELECT count(*) FROM pg_class c WHERE " + core + " AND c.relrowsecurity"
	const readOnly = `SELECT coalesce(array_agg(c.relname::text ORDER BY c.relname), '{}') FROM pg_class c
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
		AND NOT (has_table_privilege('werbot_app', c.oid, 'INSERT') AND has_table_privilege('werbot_app', c.oid, 'UPDATE')
			AND has_table_privilege('werbot_app', c.oid, 'DELETE'))`
	const eeForced = "SELECT relforcerowsecurity AND (SELECT count(*) = 2 FROM pg_policy WHERE polrelid = 'ee_rls_probe'::regclass) FROM pg_class WHERE oid = 'ee_rls_probe'::regclass"
	require.Positive(t, one[int](t, d.login, rlsTables), "control: RLS is on")
	require.Subset(t, one[[]string](t, d.login, readOnly), []string{"goose_db_version", "license"}, "control: exempt tables are read-only")

	_, err = p.DownTo(t.Context(), 760)
	require.NoError(t, err)
	assert.Zero(t, one[int](t, d.login, rlsTables))
	assert.Zero(t, one[int](t, d.login, "SELECT count(*) FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid WHERE "+core))
	assert.Empty(t, one[[]string](t, d.login, readOnly), "werbot_app writes every table again")
	assert.True(t, one[bool](t, d.login, eeForced), "the module's table keeps its row-level security")

	_, err = p.Up(t.Context())
	require.NoError(t, err)
	assert.Empty(t, catalogProblems(t, dbtest.SystemPool(t, d.login)))
}

// TestPoolDoesNotLeakOrgRows: on one pooled connection, InOrg(B) after
// InOrg(A), System or a failed InOrg(A) sees only B's rows, and a statement
// outside the helpers sees none.
func TestPoolDoesNotLeakOrgRows(t *testing.T) {
	login, url := dbtest.New(t)
	pool, err := db.Open(t.Context(), url+"&pool_max_conns=1")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	a := dbtest.NewTenant(t, login, "a")
	b := dbtest.NewTenant(t, login, "b")
	const both = "SELECT count(*) FILTER (WHERE id = $1), count(*) FILTER (WHERE id = $2) FROM resource"
	seen := func(org, user uuid.UUID) (own, other int) {
		t.Helper()
		ownID, otherID := a.Resource, b.Resource
		if org == b.ID {
			ownID, otherID = b.Resource, a.Resource
		}
		require.NoError(t, dbx.InOrg(t.Context(), pool, org, user, func(tx pgx.Tx) error {
			return tx.QueryRow(t.Context(), both, ownID, otherID).Scan(&own, &other)
		}))
		return own, other
	}
	onlyB := func(after string) {
		t.Helper()
		own, other := seen(b.ID, b.Owner)
		assert.Equal(t, [2]int{1, 0}, [2]int{own, other}, "InOrg(B) after %s", after)
		assert.Zero(t, one[int](t, pool, "SELECT count(*) FROM resource"), "no helper after %s", after)
	}

	own, other := seen(a.ID, a.Owner)
	require.Equal(t, [2]int{1, 0}, [2]int{own, other}, "control: A sees its resource only")
	onlyB("InOrg(A)")
	require.NoError(t, dbx.System(t.Context(), pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), both, a.Resource, b.Resource).Scan(&own, &other)
	}))
	require.Equal(t, [2]int{1, 1}, [2]int{own, other}, "control: System sees both")
	onlyB("System")
	assert.Error(t, dbx.InOrg(t.Context(), pool, a.ID, a.Owner, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "SELECT 1 / 0 FROM resource")
		return err
	}))
	onlyB("a failed InOrg(A)")
}
