package migrations_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
)

const partitionsOf = `SELECT count(*) FROM pg_inherits WHERE inhparent = $1::regclass AND inhrelid = to_regclass($2)`

func exists(t *testing.T, d rlsDB, rel string) bool {
	t.Helper()
	return one[bool](t, d.login, "SELECT to_regclass($1) IS NOT NULL", rel)
}

// TestMonthPartitionsSecurityDefiner: werbot_month_partitions runs as its
// owner with a fixed search_path for werbot_system only, still creates by
// LIKE + ATTACH, gives each new partition RLS, FORCE and both organization
// policies, and refuses other parents.
func TestMonthPartitionsSecurityDefiner(t *testing.T) {
	d := newRLSDB(t)
	for _, fn := range []string{"werbot_month_partitions(text, timestamptz, timestamptz)", "werbot_drop_month_partition(text)"} {
		assert.True(t, one[bool](t, d.login, "SELECT prosecdef FROM pg_proc WHERE oid = $1::regprocedure", fn), fn)
		assert.Equal(t, []string{"search_path=pg_catalog, public, pg_temp"},
			one[[]string](t, d.login, "SELECT proconfig FROM pg_proc WHERE oid = $1::regprocedure", fn), fn)
		assert.False(t, one[bool](t, d.login, "SELECT has_function_privilege('werbot_app', $1, 'EXECUTE')", fn), fn)
		assert.False(t, one[bool](t, d.login, "SELECT has_function_privilege('public', $1, 'EXECUTE')", fn), fn)
	}

	require.NoError(t, d.as(t, db.RoleSystem, "SELECT werbot_month_partitions('audit_event', '2090-01-15', '2090-03-15'), werbot_month_partitions('query_event', '2090-01-15', '2090-01-15')"))
	for _, part := range []string{"audit_event_209001", "audit_event_209002", "audit_event_209003", "query_event_209001"} {
		parent := part[:len(part)-7]
		assert.Equal(t, 1, one[int](t, d.login, partitionsOf, parent, part), part)
		assert.True(t, one[bool](t, d.login, "SELECT relrowsecurity AND relforcerowsecurity FROM pg_class WHERE oid = $1::regclass", part), part)
		assert.Equal(t, "org_isolation,system_all", one[string](t, d.login,
			"SELECT string_agg(polname, ',' ORDER BY polname) FROM pg_policy WHERE polrelid = $1::regclass", part), part)
		assert.Equal(t, db.RoleOwner, one[string](t, d.login, "SELECT relowner::regrole::text FROM pg_class WHERE oid = $1::regclass", part), part)
		// LIKE … INCLUDING DEFAULTS gives the partition its own column default.
		assert.Equal(t, 1, one[int](t, d.login, "SELECT count(*) FROM pg_attrdef WHERE adrelid = $1::regclass AND adnum = 1", part), part)
	}

	err := d.as(t, db.RoleSystem, "SELECT werbot_month_partitions('users', '2090-01-15', '2090-01-15')")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "werbot_month_partitions: unknown parent users")
	assert.False(t, exists(t, d, "users_209001"))
	assert.Equal(t, "42501", sqlState(d.as(t, db.RoleApp, "SELECT werbot_month_partitions('audit_event', '2090-04-15', '2090-04-15')")))
	assert.False(t, exists(t, d, "audit_event_209004"))
}

// TestDropMonthPartition: werbot_system drops an attached monthly partition;
// any other name, a parent, a monthly name attached to the other parent and
// werbot_app are refused and nothing is dropped.
func TestDropMonthPartition(t *testing.T) {
	d := newRLSDB(t)
	require.NoError(t, d.as(t, db.RoleSystem, "SELECT werbot_month_partitions('audit_event', '2091-01-15', '2091-02-15')"))
	require.True(t, exists(t, d, "audit_event_209101"))
	require.NoError(t, d.as(t, db.RoleSystem, "SELECT werbot_drop_month_partition('audit_event_209101')"))
	assert.False(t, exists(t, d, "audit_event_209101"))

	// A monthly name attached to the other parent.
	d.ddl(t, `CREATE TABLE audit_event_209103 (LIKE query_event INCLUDING DEFAULTS INCLUDING CONSTRAINTS);
		ALTER TABLE query_event ATTACH PARTITION audit_event_209103 FOR VALUES FROM ('2091-03-01') TO ('2091-04-01')`)
	for _, name := range []string{"users", "audit_event_2026", "audit_event", "audit_event_209199", "query_event_209102", "audit_event_209103"} {
		err := d.as(t, db.RoleSystem, "SELECT werbot_drop_month_partition($1)", name)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "werbot_drop_month_partition: not a partition "+name)
	}
	assert.True(t, exists(t, d, "users") && exists(t, d, "audit_event") && exists(t, d, "audit_event_209103"))
	assert.Equal(t, "42501", sqlState(d.as(t, db.RoleApp, "SELECT werbot_drop_month_partition('audit_event_209102')")))
	assert.True(t, exists(t, d, "audit_event_209102"))
}

// TestMigration00760DownUp: down takes the grants, the functions and the
// partition policies away and restores the 00400 werbot_month_partitions;
// up brings them back.
func TestMigration00760DownUp(t *testing.T) {
	d := newRLSDB(t)
	require.NoError(t, d.as(t, db.RoleSystem, "SELECT werbot_month_partitions('audit_event', '2093-01-15', '2093-01-15')"))
	const state = `SELECT has_table_privilege('werbot_app', 'resource', 'SELECT'),
		(SELECT prosecdef FROM pg_proc WHERE oid = 'werbot_month_partitions(text, timestamptz, timestamptz)'::regprocedure),
		has_function_privilege('public', 'werbot_month_partitions(text, timestamptz, timestamptz)', 'EXECUTE'),
		to_regprocedure('werbot_drop_month_partition(text)') IS NOT NULL AND to_regprocedure('werbot_org_rls(regclass)') IS NOT NULL,
		(SELECT relrowsecurity FROM pg_class WHERE oid = 'audit_event_209301'::regclass)`
	scan := func() [5]bool {
		var s [5]bool
		require.NoError(t, d.login.QueryRow(t.Context(), state).Scan(&s[0], &s[1], &s[2], &s[3], &s[4]))
		return s
	}
	up := [5]bool{true, true, false, true, true}
	require.Equal(t, up, scan(), "control: after 00760")

	p := provider22(t, d.owner)
	_, err := p.DownTo(t.Context(), 740)
	require.NoError(t, err)
	assert.Equal(t, [5]bool{false, false, true, false, false}, scan())
	assert.Zero(t, one[int](t, d.login, "SELECT count(*) FROM pg_default_acl WHERE defaclrole = 'werbot_owner'::regrole"))

	_, err = p.UpTo(t.Context(), 760)
	require.NoError(t, err)
	assert.Equal(t, [5]bool{true, true, false, true, false}, scan(), "up again; the partition made before stays without RLS until 00761")
	_, err = p.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, up, scan(), "00761 gives it row-level security")
}
