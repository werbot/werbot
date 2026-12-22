package migrations_test

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// bind47 binds a subject of org to every resource of the label env=prod.
func bind47(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, subjectType string, subject uuid.UUID) uuid.UUID {
	t.Helper()
	return one[uuid.UUID](t, pool, `INSERT INTO access_binding (org_id, subject_type, subject_id, label_selector, created_by)
		VALUES ($1, $2, $3, '{"env": "prod"}', $3) RETURNING id`, org, subjectType, subject)
}

func bindings47(t *testing.T, pool *pgxpool.Pool) []uuid.UUID {
	t.Helper()
	return one[[]uuid.UUID](t, pool, "SELECT coalesce(array_agg(id), '{}') FROM access_binding")
}

// TestDropBindingsOnAccountDeletion: an account, a membership, a team and an
// organization take their bindings with them, whoever deletes them and also
// when the membership goes by the cascade of its user; every other binding,
// of the same organization and of another one, stays.
func TestDropBindingsOnAccountDeletion(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	type stand struct {
		a, b, alice, team                uuid.UUID
		aliceA, aliceB, bobA, ofResource uuid.UUID
		ofTeam, otherTeam                uuid.UUID
	}
	asSystem := func(sql string, id uuid.UUID) (int64, error) {
		tag, err := sys.Exec(t.Context(), sql, id)
		return tag.RowsAffected(), err
	}
	for name, tc := range map[string]struct {
		remove func(stand) (rows int64, err error)
		gone   func(stand) []uuid.UUID
	}{
		"account": {
			func(s stand) (int64, error) { return asSystem("DELETE FROM users WHERE id = $1", s.alice) },
			func(s stand) []uuid.UUID { return []uuid.UUID{s.aliceA, s.aliceB} },
		},
		"membership": {
			func(s stand) (int64, error) {
				return d.inOrg(t, s.a, uuid.Nil, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.a, s.alice)
			},
			func(s stand) []uuid.UUID { return []uuid.UUID{s.aliceA} },
		},
		"team": {
			func(s stand) (int64, error) {
				return d.inOrg(t, s.a, uuid.Nil, "DELETE FROM team WHERE org_id = $1 AND id = $2", s.a, s.team)
			},
			func(s stand) []uuid.UUID { return []uuid.UUID{s.ofTeam} },
		},
		"organization": {
			func(s stand) (int64, error) { return asSystem("DELETE FROM organization WHERE id = $1", s.a) },
			func(s stand) []uuid.UUID { return []uuid.UUID{s.aliceA, s.bobA, s.ofTeam, s.otherTeam, s.ofResource} },
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := stand{a: dbtest.Org(t, sys), b: dbtest.Org(t, sys)}
			s.alice = dbtest.User(t, sys, s.a, "member")
			_, err := sys.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.b, s.alice)
			require.NoError(t, err)
			bob := dbtest.User(t, sys, s.a, "member")
			s.team = dbtest.Team(t, sys, s.a, s.alice, bob)
			s.aliceA, s.aliceB = bind47(t, sys, s.a, "user", s.alice), bind47(t, sys, s.b, "user", s.alice)
			s.bobA = bind47(t, sys, s.a, "user", bob)
			s.ofTeam = bind47(t, sys, s.a, "team", s.team)
			s.otherTeam = bind47(t, sys, s.a, "team", dbtest.Team(t, sys, s.a, s.alice))
			bind47(t, sys, s.b, "user", dbtest.User(t, sys, s.b, "member"))
			bind47(t, sys, s.b, "team", dbtest.Team(t, sys, s.b, s.alice))
			s.ofResource = one[uuid.UUID](t, sys, `INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by)
				VALUES ($1, 'user', $2, $3, $2) RETURNING id`, s.a, bob, dbtest.Resource(t, sys, s.a, "r47", nil))
			before, gone := bindings47(t, sys), tc.gone(s)
			require.Subset(t, before, gone)
			rows, err := tc.remove(s)
			require.NoError(t, err)
			require.EqualValues(t, 1, rows)
			stay := slices.DeleteFunc(before, func(id uuid.UUID) bool { return slices.Contains(gone, id) })
			assert.ElementsMatch(t, stay, bindings47(t, sys))
		})
	}
}

// TestDropBindingsIgnoresTemporaryTable: a temporary table of the session
// does not stand in for access_binding in the trigger.
func TestDropBindingsIgnoresTemporaryTable(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	alice := dbtest.User(t, sys, a, "member")
	bind47(t, sys, a, "user", alice)
	ofB := bind47(t, sys, b, "user", dbtest.User(t, sys, b, "member"))
	require.NoError(t, dbx.InOrg(t.Context(), d.login, a, uuid.Nil, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "CREATE TEMPORARY TABLE access_binding (org_id uuid, subject_type text, subject_id uuid) ON COMMIT DROP"); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", a, alice)
		return err
	}))
	assert.Equal(t, []uuid.UUID{ofB}, bindings47(t, sys))
}

// TestLeftoverBindingsRemoved: 00860 deletes the bindings whose user is gone
// or no longer a member and whose team is gone, also on the data of v1.2.0
// (schema 740); those of members, disabled ones too, and of teams, empty ones
// too, stay, and organization B keeps every binding. Down and up again
// changes no row.
func TestLeftoverBindingsRemoved(t *testing.T) {
	for name, from := range map[string]int64{"v1.2.0": 740, "before 00860": 821} {
		t.Run(name, func(t *testing.T) {
			owner := ownerDB(t)
			pool := rowsPool(t, owner)
			pr := provider22(t, owner)
			_, err := pr.DownTo(t.Context(), from)
			require.NoError(t, err)

			a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
			member, disabled, ofB := dbtest.User(t, pool, a, "member"), dbtest.User(t, pool, a, "member"), dbtest.User(t, pool, b, "member")
			_, err = pool.Exec(t.Context(), "UPDATE membership SET disabled_at = now(), disabled_reason = 'manual' WHERE user_id = $1", disabled)
			require.NoError(t, err)
			team, teamB := dbtest.Team(t, pool, a), dbtest.Team(t, pool, b, ofB)
			stayB := []uuid.UUID{bind47(t, pool, b, "user", ofB), bind47(t, pool, b, "team", teamB)}
			stay := append([]uuid.UUID{bind47(t, pool, a, "user", member), bind47(t, pool, a, "user", disabled), bind47(t, pool, a, "team", team)}, stayB...)
			left := []uuid.UUID{
				bind47(t, pool, a, "user", uuid.New()), // no such user
				bind47(t, pool, a, "user", ofB),        // a member of B only
				bind47(t, pool, a, "user", team),       // the id of a team is no user
				bind47(t, pool, a, "team", uuid.New()),
				bind47(t, pool, a, "team", teamB),
				bind47(t, pool, a, "team", member),
			}
			require.ElementsMatch(t, append(left, stay...), bindings47(t, pool))

			_, err = pr.Up(t.Context())
			require.NoError(t, err)
			assert.ElementsMatch(t, stay, bindings47(t, pool))
			assert.ElementsMatch(t, stayB, one[[]uuid.UUID](t, pool, "SELECT array_agg(id) FROM access_binding WHERE org_id = $1", b))

			_, err = pr.DownTo(t.Context(), 821)
			require.NoError(t, err)
			_, err = pr.Up(t.Context())
			require.NoError(t, err)
			assert.ElementsMatch(t, stay, bindings47(t, pool), "up again")
		})
	}
}

// looseFunctions lists the functions outside the system schemas that a
// trigger runs or that run as their owner and do not fix exactly the
// search_path of Werbot, which puts the temporary tables of a session last.
func looseFunctions(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	return one[[]string](t, pool, `SELECT coalesce(array_agg(p.proname::text ORDER BY p.proname), '{}') FROM pg_proc p
		WHERE p.pronamespace <> ALL ('{pg_catalog,information_schema}'::regnamespace[])
		  AND (p.prosecdef OR p.prorettype IN ('trigger'::regtype, 'event_trigger'::regtype)
			OR EXISTS (SELECT 1 FROM pg_trigger t WHERE t.tgfoid = p.oid))
		  AND NOT coalesce('search_path=pg_catalog, public, pg_temp' = ANY (p.proconfig), false)`)
}

// TestTriggerFunctionsFixSearchPath: every function of the core that a
// trigger runs or that runs as its owner fixes its search_path. Before 00860
// the check finds the three trigger functions; a new one without a
// search_path, or with another one, is found too.
func TestTriggerFunctionsFixSearchPath(t *testing.T) {
	owner := ownerDB(t)
	pr := provider22(t, owner)
	assert.Empty(t, looseFunctions(t, owner))
	_, err := pr.DownTo(t.Context(), 821)
	require.NoError(t, err)
	assert.Equal(t, []string{"access_binding_drop_member", "access_binding_drop_team", "werbot_notify_org_changed"}, looseFunctions(t, owner))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Empty(t, looseFunctions(t, owner), "up again")

	_, err = owner.Exec(t.Context(), `
		CREATE FUNCTION cat_trigger() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END';
		CREATE FUNCTION cat_temp_first() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public AS 'BEGIN RETURN NULL; END';
		CREATE FUNCTION cat_definer() RETURNS int LANGUAGE sql SECURITY DEFINER AS 'SELECT 1';
		CREATE FUNCTION cat_plain() RETURNS int LANGUAGE sql AS 'SELECT 1'`)
	require.NoError(t, err)
	assert.Equal(t, []string{"cat_definer", "cat_temp_first", "cat_trigger"}, looseFunctions(t, owner))
}

// TestForeignKeyIndexes47: deleting a resource or an approval finds its
// sessions and grants by an index; the plans are those of the statement a
// foreign key ON DELETE SET NULL runs. Down drops the indexes.
func TestForeignKeyIndexes47(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	pr := provider22(t, owner)
	plan := func(table, column string) string {
		t.Helper()
		var out string
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), "SET LOCAL enable_seqscan = off"); err != nil {
				return err
			}
			return tx.QueryRow(t.Context(), "EXPLAIN (FORMAT JSON) UPDATE ONLY "+table+" SET "+column+" = NULL WHERE '"+uuid.NewString()+"' = "+column).Scan(&out)
		}))
		return out
	}
	sessions, grants := plan("session", "resource_id"), plan("access_grant", "approval_id")
	assert.Contains(t, sessions, "session_resource_idx")
	assert.Contains(t, sessions, `"Index Cond": "(resource_id = `)
	assert.Contains(t, grants, "access_grant_approval_idx")
	assert.Contains(t, grants, `"Index Cond": "(approval_id = `)
	_, err := pr.DownTo(t.Context(), 821)
	require.NoError(t, err)
	assert.NotContains(t, plan("session", "resource_id"), "session_resource_idx")
	assert.NotContains(t, plan("access_grant", "approval_id"), "access_grant_approval_idx")
}

// TestMigrationOrgExport: an export is ready only with its place, key and end, and
// failed exactly with a code; its store has the check of recording.store. A
// transaction of B neither sees nor changes the exports of A, which stay when the
// one who asked is deleted and go with their organization. Down drops the table.
func TestMigrationOrgExport(t *testing.T) {
	owner := ownerDB(t)
	pr := provider22(t, owner)
	tables := func() int { return count22(t, owner, "SELECT count(*) FROM pg_class WHERE relname = 'org_export'") }
	assert.Equal(t, 1, tables())
	_, err := pr.DownTo(t.Context(), 862)
	require.NoError(t, err)
	assert.Zero(t, tables())
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, tables(), "up again")

	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	alice := dbtest.User(t, sys, a, "owner")
	insert := func(in, org uuid.UUID) (int64, error) {
		return d.inOrg(t, in, uuid.Nil, "INSERT INTO org_export (org_id, requested_by) SELECT $1, max(user_id::text)::uuid FROM membership WHERE org_id = $1", org)
	}
	for _, org := range []uuid.UUID{a, b} {
		n, err := insert(org, org)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
	}
	row := func(org uuid.UUID) string {
		t.Helper()
		return one[string](t, sys, "SELECT (to_jsonb(e) - 'id' - 'org_id' - 'created_at')::text FROM org_export e WHERE org_id = $1", org)
	}
	assert.JSONEq(t, `{"requested_by": "`+alice.String()+`", "status": "pending", "store": null, "enc_key": null, "object_key": null,
		"bytes": 0, "skipped_recordings": 0, "failure_code": null, "expires_at": null, "replaced_by": null}`, row(a))
	ofB := row(b)

	const place = "store = 'org:0123456789abcdef0123456789abcdef', enc_key = 'org:00000000', object_key = 'k', expires_at = now()"
	set := func(set string) string {
		t.Helper()
		_, err := d.inOrg(t, a, uuid.Nil, "UPDATE org_export SET "+set+" WHERE org_id = $1", a)
		return sqlState(err)
	}
	for _, bad := range []string{"status = 'done'", "status = 'ready'", "status = 'failed'", "failure_code = 'x'", "store = 'gcs'", "store = 'org:x'",
		"bytes = -1", "skipped_recordings = -1", "status = 'failed', failure_code = ''", "status = 'failed', failure_code = 'https://x/'",
		"status = 'ready', store = 'fs', enc_key = 'k', object_key = 'k'", "replaced_by = gen_random_uuid()",
		"status = 'expired', replaced_by = id"} {
		assert.Equal(t, "23514", set(bad), bad)
	}
	for _, good := range []string{"status = 'running', store = 'fs'", "status = 'failed', failure_code = 'not an S3 answer'",
		"status = 'ready', failure_code = NULL, " + place, "status = 'expired'"} {
		assert.Empty(t, set(good), good)
	}

	_, err = insert(b, a)
	assert.Equal(t, "42501", sqlState(err), "B writes no row of A")
	for _, sql := range []string{"UPDATE org_export SET bytes = 7 WHERE org_id = $1", "DELETE FROM org_export WHERE org_id = $1"} {
		n, err := d.inOrg(t, b, uuid.Nil, sql, a)
		require.NoError(t, err)
		assert.Zero(t, n, sql)
	}
	assert.Equal(t, 1, d.countInOrg(t, b, uuid.Nil, "SELECT count(*) FROM org_export"))
	_, err = sys.Exec(t.Context(), "DELETE FROM users WHERE id = $1", alice)
	require.NoError(t, err)
	assert.Contains(t, row(a), `"requested_by": null`)
	_, err = sys.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", a)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, sys, "SELECT count(*) FROM org_export"))
	assert.Equal(t, ofB, row(b))
}
