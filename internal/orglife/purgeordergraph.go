package orglife

import (
	"context"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
)

// purgeNames begins both queries: the tables of every schema by the name they have
// here, those outside of public with their schema.
const purgeNames = `WITH t AS (SELECT c.*, CASE n.nspname WHEN 'public' THEN '' ELSE n.nspname || '.' END || c.relname AS name,
    n.nspname = 'public' AS public FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace)
`

// purgeTables reads every table: whether it is in public and has an org_id, whether
// werbot_system can delete all rows with it, and the functions of its triggers on a
// deletion. The row-level security must let werbot_system do everything with every
// row, and nothing beside it may restrict that. Partitions and their triggers are
// left to their parents.
const purgeTables = purgeNames + `SELECT t.name, t.public AND a.attnum IS NOT NULL,
    coalesce(a.atttypid = 'uuid'::regtype, false) AND NOT t.relhasrules
        AND has_table_privilege('werbot_system', t.oid, 'SELECT') AND has_table_privilege('werbot_system', t.oid, 'DELETE')
        AND coalesce((SELECT bool_and(p.polpermissive) AND bool_or(p.polcmd = '*' AND pg_get_expr(p.polqual, p.polrelid) = 'true')
            FROM pg_policy p WHERE p.polrelid = t.oid AND p.polroles && ARRAY[0::oid, 'werbot_system'::regrole::oid]), false),
    ARRAY(SELECT DISTINCT f.proname::text FROM pg_trigger g JOIN pg_proc f ON f.oid = g.tgfoid
        WHERE coalesce(pg_partition_root(g.tgrelid), g.tgrelid) = t.oid AND NOT g.tgisinternal AND g.tgtype & 8 <> 0)
FROM t LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = 'org_id' AND NOT a.attisdropped
WHERE t.relkind IN ('r', 'p', 'm', 'f') AND NOT t.relispartition ORDER BY 1`

// purgeReferences reads the foreign keys and what they do with the rows of the
// child when those of the parent go: whether they delete them, and surely, because
// no column of the key but org_id can be NULL; whether a row of the child that is
// still there can stop the deletion. A key that clears a column stops it when the
// column cannot be NULL, or when a trigger before the update that is not in $1 may
// refuse: its name is the last column.
const purgeReferences = purgeNames + `SELECT c.name, p.name, k.conname::text, k.confdeltype = 'c',
    k.confdeltype = 'c' AND NOT EXISTS (SELECT 1 FROM pg_attribute a
        WHERE a.attrelid = k.conrelid AND a.attnum = ANY (k.conkey) AND NOT a.attnotnull AND a.attname <> 'org_id'),
    k.confdeltype IN ('a', 'r', 'd') OR k.confdeltype = 'n' AND EXISTS (SELECT 1 FROM pg_attribute a
        WHERE a.attrelid = k.conrelid AND a.attnum = ANY (coalesce(k.confdelsetcols, k.conkey)) AND a.attnotnull),
    coalesce((SELECT min(g.tgname::text) FROM pg_trigger g JOIN pg_proc f ON f.oid = g.tgfoid
        WHERE k.confdeltype = 'n' AND coalesce(pg_partition_root(g.tgrelid), g.tgrelid) = c.oid AND NOT g.tgisinternal
            AND g.tgtype & 18 = 18 AND f.proname <> ALL ($1)), '')
FROM pg_constraint k
JOIN t c ON c.oid = coalesce(pg_partition_root(k.conrelid), k.conrelid)
JOIN t p ON p.oid = coalesce(pg_partition_root(k.confrelid), k.confrelid)
WHERE k.contype = 'f' AND k.conenforced ORDER BY 1, 2, 3`

// purgeKey is a foreign key.
type purgeKey struct {
	child, parent, name     string
	cascades, surely, stops bool
	trigger                 string // on the update of a cleared column, may refuse
}

// refuses reports whether a row of the child can stop the deletion of its parent.
func (k purgeKey) refuses() bool { return k.stops || k.trigger != "" }

// purgeGraph is what the catalog says about the tables.
type purgeGraph struct {
	after    map[string][]string // the tables whose rows go after those of a table
	cascades map[string][]string // the tables that can lose rows with those of a table
	surely   map[string][]string // the tables of cascades whose rows cannot stay
	owned    map[string]bool     // the tables with an org_id: whether werbot_system can delete all their rows
	refusing map[string]string   // the tables that may refuse a deletion, with the function of a trigger
	keys     []purgeKey
}

func readPurgeGraph(ctx context.Context, tx pgx.Tx) (*purgeGraph, error) {
	g := &purgeGraph{after: map[string][]string{}, cascades: map[string][]string{}, surely: map[string][]string{},
		owned: map[string]bool{}, refusing: map[string]string{}}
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
		g.addTriggers(table, functions)
		return nil
	}); err != nil {
		return nil, err
	}
	if rows, err = tx.Query(ctx, purgeReferences, slices.Collect(maps.Keys(clearTriggers))); err != nil {
		return nil, err
	}
	var k purgeKey
	_, err = pgx.ForEachRow(rows, []any{&k.child, &k.parent, &k.name, &k.cascades, &k.surely, &k.stops, &k.trigger}, func() error {
		g.addKey(k)
		return nil
	})
	return g, err
}

// addTriggers takes in the functions of the triggers of table on a deletion.
func (g *purgeGraph) addTriggers(table string, functions []string) {
	for _, f := range functions {
		cleared, ok := clearTriggers[f]
		switch {
		case !ok:
			g.refusing[table] = f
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
	if k.surely {
		g.surely[k.parent] = append(g.surely[k.parent], k.child)
	}
	if k.child != k.parent {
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
