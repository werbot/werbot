package orglife

import (
	"context"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
)

// purgeTables reads every table: whether it has an org_id, whether werbot_system can
// delete all rows with it, and the functions of its triggers on a deletion.
// Partitions and their triggers are left to their parents.
const purgeTables = `SELECT t.relname::text, a.attnum IS NOT NULL,
    coalesce(a.atttypid = 'uuid'::regtype, false) AND NOT t.relhasrules
        AND has_table_privilege('werbot_system', t.oid, 'SELECT') AND has_table_privilege('werbot_system', t.oid, 'DELETE')
        AND EXISTS (SELECT 1 FROM pg_policy p WHERE p.polrelid = t.oid AND p.polname = 'system_all' AND pg_get_expr(p.polqual, p.polrelid) = 'true'),
    ARRAY(SELECT DISTINCT f.proname::text FROM pg_trigger g JOIN pg_proc f ON f.oid = g.tgfoid
        WHERE coalesce(pg_partition_root(g.tgrelid), g.tgrelid) = t.oid AND NOT g.tgisinternal AND g.tgtype & 8 <> 0)
FROM pg_class t LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = 'org_id' AND NOT a.attisdropped
WHERE t.relnamespace = 'public'::regnamespace AND t.relkind IN ('r', 'p', 'm', 'f') AND NOT t.relispartition AND t.relname <> 'organization'`

// purgeReferences reads the foreign keys and what they do with the rows of the
// child when those of the parent go: whether they delete them, and whether a row of
// the child that is still there can stop the deletion. A key that clears a column
// stops it when the column cannot be NULL or a trigger on an update that is not in
// $1 may refuse.
const purgeReferences = `SELECT c.relname::text, p.relname::text, k.confdeltype = 'c',
    k.confdeltype IN ('a', 'r', 'd') OR k.confdeltype = 'n' AND (
        EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = k.conrelid AND a.attnotnull AND a.attnum = ANY (coalesce(k.confdelsetcols, k.conkey)))
        OR EXISTS (SELECT 1 FROM pg_trigger g JOIN pg_proc f ON f.oid = g.tgfoid
            WHERE g.tgrelid = c.oid AND NOT g.tgisinternal AND g.tgtype & 16 <> 0 AND f.proname <> ALL ($1)))
FROM pg_constraint k
JOIN pg_class c ON c.oid = coalesce(pg_partition_root(k.conrelid), k.conrelid)
JOIN pg_class p ON p.oid = coalesce(pg_partition_root(k.confrelid), k.confrelid)
WHERE k.contype = 'f' AND c.relnamespace = 'public'::regnamespace AND p.relnamespace = 'public'::regnamespace
ORDER BY 1, 2`

// purgeKey is a foreign key.
type purgeKey struct {
	child, parent   string
	cascades, stops bool
}

// purgeGraph is what the catalog says about the tables.
type purgeGraph struct {
	after    map[string][]string // every table but organization, with those whose rows go after its rows
	cascades map[string][]string // the tables that lose rows with those of a table
	owned    map[string]bool     // the tables with an org_id: whether werbot_system can delete all their rows
	refusing []string            // the tables that may refuse a deletion
	keys     []purgeKey
}

func readPurgeGraph(ctx context.Context, tx pgx.Tx) (*purgeGraph, error) {
	g := &purgeGraph{after: map[string][]string{}, cascades: map[string][]string{}, owned: map[string]bool{}}
	rows, err := tx.Query(ctx, purgeTables)
	if err != nil {
		return nil, err
	}
	var (
		table            string
		owned, deletable bool
		functions        []string
	)
	if _, err = pgx.ForEachRow(rows, []any{&table, &owned, &deletable, &functions}, func() error {
		if owned && unpurged[table] == "" {
			g.owned[table] = deletable
		}
		g.addTable(table, functions)
		return nil
	}); err != nil {
		return nil, err
	}
	if rows, err = tx.Query(ctx, purgeReferences, slices.Collect(maps.Keys(clearTriggers))); err != nil {
		return nil, err
	}
	var k purgeKey
	_, err = pgx.ForEachRow(rows, []any{&k.child, &k.parent, &k.cascades, &k.stops}, func() error {
		g.addKey(k)
		return nil
	})
	return g, err
}

// addTable takes in a table with the functions of its triggers.
func (g *purgeGraph) addTable(table string, functions []string) {
	if _, ok := g.after[table]; !ok {
		g.after[table] = nil // a table without references has its place in the order too
	}
	for _, f := range functions {
		cleared, ok := clearTriggers[f]
		switch {
		case !ok:
			g.refusing = append(g.refusing, table)
		case cleared != "":
			g.after[cleared] = append(g.after[cleared], table)
		}
	}
}

func (g *purgeGraph) addKey(k purgeKey) {
	g.keys = append(g.keys, k)
	if k.cascades {
		g.cascades[k.parent] = append(g.cascades[k.parent], k.child)
	}
	// The row of the organization is always the last. A key of a table to itself
	// counts only when it keeps a row until those that name it are gone.
	if k.child != "organization" && k.parent != "organization" && (k.child != k.parent || k.stops) {
		g.after[k.child] = append(g.after[k.child], k.parent)
	}
}

// reach returns the tables of from with 1 and all that edges lead to from them, each
// with 1 more than the nearest table that leads to it.
func reach(edges map[string][]string, from ...string) map[string]int {
	out := map[string]int{}
	for step := 1; len(from) > 0; step++ {
		var next []string
		for _, table := range from {
			if out[table] == 0 {
				out[table] = step
				next = append(next, edges[table]...)
			}
		}
		from = next
	}
	return out
}
