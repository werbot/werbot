package orglife

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// newRowsRig is a database with two organizations that have a row in every table.
func newRowsRig(t *testing.T) *rig {
	t.Helper()
	pool, _ := dbtest.New(t)
	return &rig{pool: pool, sys: dbtest.SystemPool(t, pool),
		a: dbtest.NewFullTenant(t, pool, "a"), b: dbtest.NewFullTenant(t, pool, "b")}
}

// migrate runs sql as the migration of a module does.
func (r *rig) migrate(t *testing.T, sql string) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, r.pool).Exec(t.Context(), sql)
	require.NoError(t, err, sql)
}

func (r *rig) purgeOrder(t *testing.T) (batches, last []string, err error) {
	t.Helper()
	err = dbx.System(t.Context(), r.pool, dbx.ReasonPurge, func(tx pgx.Tx) (err error) {
		batches, last, err = PurgeOrder(t.Context(), tx)
		return err
	})
	return batches, last, err
}

// requireOrder checks that each of tables is in order, before the next one.
func requireOrder(t *testing.T, order []string, tables ...string) {
	t.Helper()
	before := -1
	for _, table := range tables {
		i := slices.Index(order, table)
		require.Greater(t, i, before, "%s of %v in %v", table, tables, order)
		before = i
	}
}

// TestPurgeOrder: every table that names an organization is there once, a child
// before its parents, without partitions and without the tables of unpurged.
func TestPurgeOrder(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	batches, last, err := r.purgeOrder(t)
	require.NoError(t, err)
	t.Logf("%d tables: %s", len(batches), strings.Join(batches, ", "))
	assert.Empty(t, last, "a new trigger on a deletion: put its function into clearTriggers if it lets every row go")

	all := one[[]string](t, r, `SELECT array_agg(table_name::text) FROM information_schema.columns
		WHERE table_schema = 'public' AND column_name = 'org_id' AND table_name !~ '_\d{6}$'`)
	require.Greater(t, len(all), 60, "control")
	assert.ElementsMatch(t, slices.DeleteFunc(all, func(s string) bool { return s == "oauth_signing_key" }), batches)
	require.Positive(t, one[int](t, r, "SELECT count(*) FROM pg_class WHERE relispartition AND relkind = 'r'"), "control: partitions")

	keys := one[[]string](t, r, `SELECT array_agg(DISTINCT conrelid::regclass || ' ' || confrelid::regclass) FROM pg_constraint
		WHERE contype = 'f' AND conparentid = 0 AND conrelid <> confrelid AND conrelid::regclass::text = ANY ($1) AND confrelid::regclass::text = ANY ($1)`, batches)
	require.Greater(t, len(keys), 50, "control")
	for _, key := range keys {
		requireOrder(t, batches, strings.Fields(key)...)
	}
	requireOrder(t, batches, "session", "resource", "gateway")
}

// TestPurgeOrderClearTriggers: the table that a trigger clears goes before the
// table of the trigger, also where nothing else says so, and a function that is in
// no trigger has no line.
func TestPurgeOrderClearTriggers(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	// Without the triggers the bindings would now go after the teams.
	r.migrate(t, `CREATE UNIQUE INDEX ON access_binding (org_id, id);
		CREATE TABLE mod_1 (org_id uuid, id uuid, UNIQUE (org_id, id), FOREIGN KEY (org_id, id) REFERENCES access_binding (org_id, id) ON DELETE CASCADE);
		CREATE TABLE mod_2 (org_id uuid, id uuid, UNIQUE (org_id, id), FOREIGN KEY (org_id, id) REFERENCES mod_1 (org_id, id) ON DELETE CASCADE);
		CREATE TABLE mod_3 (org_id uuid, id uuid, FOREIGN KEY (org_id, id) REFERENCES mod_2 (org_id, id) ON DELETE CASCADE);
		SELECT werbot_org_rls('mod_1'), werbot_org_rls('mod_2'), werbot_org_rls('mod_3')`)
	batches, last, err := r.purgeOrder(t)
	require.NoError(t, err)
	assert.Empty(t, last)
	requireOrder(t, batches, "mod_3", "mod_2", "mod_1", "access_binding", "team")
	requireOrder(t, batches, "access_binding", "membership")

	for function := range clearTriggers {
		assert.Positive(t, one[int](t, r, `SELECT count(*) FROM pg_trigger g JOIN pg_proc p ON p.oid = g.tgfoid
			WHERE p.proname = $1 AND g.tgtype & 8 <> 0`, function), "%s is gone: remove its line", function)
	}
}

// refusing makes tables of a module that keep signed rows while their
// organization is there: mod_signed, the parent mod_plan of its parent mod_link,
// which has no org_id, and mod_note, a child of mod_signed that refuses nothing.
const refusing = `CREATE TABLE mod_plan (id uuid PRIMARY KEY, org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE);
	CREATE TABLE mod_link (id uuid PRIMARY KEY REFERENCES mod_plan (id) ON DELETE CASCADE);
	CREATE TABLE mod_signed (id uuid PRIMARY KEY REFERENCES mod_link (id) ON DELETE CASCADE, org_id uuid NOT NULL);
	CREATE TABLE mod_note (id uuid REFERENCES mod_signed (id) ON DELETE CASCADE, org_id uuid NOT NULL);
	SELECT werbot_org_rls('mod_plan'), werbot_org_rls('mod_signed'), werbot_org_rls('mod_note');
	CREATE FUNCTION mod_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF EXISTS (SELECT 1 FROM organization WHERE id = OLD.org_id) THEN RAISE EXCEPTION 'signed'; END IF;
		RETURN OLD; END $$;
	CREATE TRIGGER mod_refuse %s DELETE ON mod_signed FOR EACH ROW EXECUTE FUNCTION mod_refuse()`

// TestPurgeOrderRefusingTriggers: a table with a trigger that nobody knows and
// everything it hangs on wait for the row of the organization, whenever the
// trigger runs. Its children do not.
func TestPurgeOrderRefusingTriggers(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"BEFORE", "AFTER"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			r := newRowsRig(t)
			r.migrate(t, strings.ReplaceAll(refusing, "%s", when))
			batches, last, err := r.purgeOrder(t)
			require.NoError(t, err)
			assert.Equal(t, []string{"mod_signed", "mod_plan"}, last)
			assert.Contains(t, batches, "mod_note")
			assert.Contains(t, batches, "membership")
			for _, table := range last {
				assert.NotContains(t, batches, table)
			}
		})
	}
}

// TestPurgeOrderRefusals: with a cycle of foreign keys, a table that names an
// organization in a way nobody decided, or rows that werbot_system does not see,
// there is no order and nothing is deleted.
func TestPurgeOrderRefusals(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ sql, want string }{
		"cycle": {`CREATE TABLE mod_x (id uuid PRIMARY KEY, org_id uuid); CREATE TABLE mod_y (id uuid PRIMARY KEY REFERENCES mod_x);
			ALTER TABLE mod_x ADD FOREIGN KEY (id) REFERENCES mod_y; SELECT werbot_org_rls('mod_x')`, "orglife: fk cycle: mod_x, mod_y"},
		"cycle through itself": {`CREATE TABLE mod_x (id uuid PRIMARY KEY, org_id uuid, parent uuid REFERENCES mod_x); SELECT werbot_org_rls('mod_x')`,
			"orglife: fk cycle: mod_x"},
		"no policy":     {"CREATE TABLE mod_x (org_id uuid)", "orglife: purge order: nobody decided how the rows of mod_x go"},
		"another name":  {"CREATE TABLE mod_x (tenant uuid REFERENCES organization (id) ON DELETE CASCADE)", "orglife: purge order: nobody decided how the rows of mod_x go"},
		"policy hidden": {"ALTER POLICY system_all ON team USING (false)", "orglife: purge order: nobody decided how the rows of team go"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRowsRig(t)
			before := r.unnamed(t, "")
			_, _, err := r.purgeOrder(t)
			require.NoError(t, err, "control")
			r.migrate(t, c.sql)
			_, _, err = r.purgeOrder(t)
			require.EqualError(t, err, c.want)
			n, err := PurgeTables(t.Context(), r.pool, r.a.ID)
			require.EqualError(t, err, c.want)
			assert.Zero(t, n)
			r.migrate(t, "ALTER POLICY system_all ON team USING (true); DROP TABLE IF EXISTS mod_x, mod_y CASCADE")
			assert.Equal(t, before, r.unnamed(t, ""), "nothing is deleted")
		})
	}
}
