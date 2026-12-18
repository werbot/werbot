package migrations_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

type relation struct {
	name          string
	rls, force    bool
	hasOrg        bool
	policies      map[string]policy
	appWrites     bool // werbot_app holds INSERT, UPDATE and DELETE
	appWritesSome bool // werbot_app holds one of them
}

const relationsSQL = `SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity,
	EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'org_id' AND NOT a.attisdropped),
	coalesce((SELECT jsonb_object_agg(p.polname, jsonb_build_object('roles', p.polroles::regrole[]::text[], 'cmd', p.polcmd,
		'qual', coalesce(pg_get_expr(p.polqual, p.polrelid), ''), 'check', coalesce(pg_get_expr(p.polwithcheck, p.polrelid), '')))
		FROM pg_policy p WHERE p.polrelid = c.oid), '{}'),
	bool_and(has_table_privilege('werbot_app', c.oid, p)), bool_or(has_table_privilege('werbot_app', c.oid, p))
FROM pg_class c, unnest(ARRAY['INSERT', 'UPDATE', 'DELETE']) p
WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
GROUP BY c.oid ORDER BY c.relname`

func exemptReason(name string) string {
	for k, why := range rlsExempt {
		if k == name || (strings.HasSuffix(k, "%") && strings.HasPrefix(name, strings.TrimSuffix(k, "%"))) {
			return why
		}
	}
	return ""
}

// catalogProblems lists every breach of the rules (a)–(f) of Task 4b.
func catalogProblems(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), relationsSQL)
	require.NoError(t, err)
	rels, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (relation, error) {
		var x relation
		err := r.Scan(&x.name, &x.rls, &x.force, &x.hasOrg, &x.policies, &x.appWrites, &x.appWritesSome)
		return x, err
	})
	require.NoError(t, err)
	var out []string
	for _, r := range rels {
		out = append(out, tableProblems(r)...)
	}
	out = append(out, roleProblems(t, pool)...)
	return append(out, routineProblems(t, pool)...)
}

// tableProblems: (a) organization tables, (b) classes, (c) exempt grants.
func tableProblems(r relation) []string {
	if exemptReason(r.name) != "" {
		return exemptProblems(r)
	}
	want := classPolicies(r.name, r.hasOrg)
	if want == nil {
		return []string{fmt.Sprintf("table %s is not classified", r.name)}
	}
	return policyProblems(r, want)
}

// policyProblems checks RLS + FORCE and that the policies of r are exactly
// want: names, roles, command, USING and WITH CHECK.
func policyProblems(r relation, want map[string]policy) []string {
	var out []string
	if !r.rls || !r.force {
		out = append(out, fmt.Sprintf("table %s: row level security %v, force %v", r.name, r.rls, r.force))
	}
	if got, names := keys(r.policies), keys(want); !slices.Equal(got, names) {
		out = append(out, fmt.Sprintf("table %s: policies %v, want %v", r.name, got, names))
	}
	for _, name := range keys(want) {
		if got, ok := r.policies[name]; ok && !samePolicy(got, want[name]) {
			out = append(out, fmt.Sprintf("table %s: policy %s is %+v, want %+v", r.name, name, got, want[name]))
		}
	}
	return out
}

// exemptProblems: no RLS; werbot_app writes river_% and only reads the
// rest. Module version tables (goose_db_version_<module>) are made after
// 00761 and keep the default grants until the module migrator revokes them
// (T7/T10a); the core goose_db_version is checked.
func exemptProblems(r relation) []string {
	river, module := strings.HasPrefix(r.name, "river_"), strings.HasPrefix(r.name, "goose_db_version_")
	switch {
	case r.rls || len(r.policies) > 0:
		return []string{fmt.Sprintf("table %s is exempt but has row level security", r.name)}
	case river && !r.appWrites:
		return []string{fmt.Sprintf("table %s: werbot_app must write the River queue", r.name)}
	case !river && !module && r.appWritesSome:
		return []string{fmt.Sprintf("table %s: werbot_app must only read an exempt table", r.name)}
	}
	return nil
}

func keys(m map[string]policy) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// roleProblems: (d) working roles bypass nothing and truncate nothing.
func roleProblems(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT r.rolname FROM pg_roles r WHERE r.rolname IN ('werbot_app', 'werbot_system')
		AND (r.rolbypassrls OR r.rolsuper OR pg_has_role(r.oid, 'werbot_owner', 'MEMBER')
			OR EXISTS (SELECT 1 FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
				AND has_table_privilege(r.oid, c.oid, 'TRUNCATE')))`)
	require.NoError(t, err)
	bad, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	var out []string
	for _, r := range bad {
		out = append(out, fmt.Sprintf("role %s bypasses RLS, is a superuser, a member of werbot_owner or may TRUNCATE", r))
	}
	return out
}

// routineProblems: (e) views run as the invoker, (f) SECURITY DEFINER only
// for secdefAllow and always with a search_path.
func routineProblems(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT 'view ' || relname FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'v'
			AND NOT coalesce('security_invoker=true' = ANY (reloptions), false)
		UNION ALL SELECT 'function ' || proname FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND prosecdef
			AND (NOT proname = ANY ($1) OR NOT EXISTS (SELECT 1 FROM unnest(proconfig) c WHERE c LIKE 'search\_path=%'))`, secdefAllow)
	require.NoError(t, err)
	bad, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	var out []string
	for _, r := range bad {
		out = append(out, r+": views need security_invoker, SECURITY DEFINER only from secdefAllow with a search_path")
	}
	return out
}

// TestRLSCatalog: every table and partition of public is classified and
// carries exactly the policies of its class; working roles bypass nothing.
func TestRLSCatalog(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	require.Empty(t, catalogProblems(t, sys))

	// The check itself: an unclassified table, an organization table and a
	// partition without policies, a policy wider than its class (USING of an
	// organization table, USING of a user table, WITH CHECK of a special
	// table), a werbot_app write grant on an exempt table or on the core
	// version table and a SECURITY DEFINER function outside the list are each
	// reported; a module's goose version table is classified.
	d.ddl(t, `CREATE TABLE cat_new (id int); CREATE TABLE cat_org (org_id uuid); CREATE TABLE goose_db_version_ee_cat (id int);
		SELECT werbot_rls_off('audit_event_`+monthNow()+`'::regclass);
		ALTER POLICY org_isolation ON membership USING (org_id = NULLIF(current_setting('werbot.org_id', true), '')::uuid OR org_id IS NOT NULL);
		ALTER POLICY user_write ON webauthn_credential USING (true);
		ALTER POLICY org_self ON organization WITH CHECK (true);
		GRANT INSERT ON license, goose_db_version TO werbot_app;
		CREATE FUNCTION cat_definer() RETURNS int LANGUAGE sql SECURITY DEFINER AS 'SELECT 1'`)
	got := strings.Join(catalogProblems(t, sys), "\n")
	for _, want := range []string{"table cat_new is not classified", "table cat_org: row level security false",
		"table audit_event_" + monthNow() + ": policies [], want [org_isolation system_all]",
		"table membership: policy org_isolation", "table webauthn_credential: policy user_write", "table organization: policy org_self",
		"table license: werbot_app must only read", "table goose_db_version: werbot_app must only read", "function cat_definer"} {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, "goose_db_version_ee_cat")
}
