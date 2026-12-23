package orglife

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// clearTriggers are the functions of triggers on a deletion that let every row go,
// each with the table that it clears before ("" for none). A table with a trigger
// of any other function may refuse to give up its rows, such as a signed review.
var clearTriggers = map[string]string{
	"access_binding_drop_member": "access_binding",
	"access_binding_drop_team":   "access_binding",
	"werbot_notify_org_changed":  "",
}

// unpurged are the tables that name an organization and are not in PurgeOrder.
var unpurged = map[string]string{
	"oauth_signing_key": "a key of the installation: while the key store of the organization seals one, its foreign key refuses the end of the organization",
	"user_ssh_key":      "keys of accounts: those bound to the organization go with its row",
}

// purgeTables reads every table: whether a column names an organization, whether
// werbot_system sees all its rows, and the functions of its triggers on a deletion.
// Partitions and their triggers are left to their parents.
const purgeTables = `SELECT t.relname::text,
    EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = t.oid AND a.attname = 'org_id' AND NOT a.attisdropped)
        OR EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conrelid = t.oid AND k.contype = 'f' AND k.confrelid = 'public.organization'::regclass),
    EXISTS (SELECT 1 FROM pg_policy p WHERE p.polrelid = t.oid AND p.polname = 'system_all' AND pg_get_expr(p.polqual, p.polrelid) = 'true'),
    ARRAY(SELECT DISTINCT f.proname::text FROM pg_trigger g JOIN pg_proc f ON f.oid = g.tgfoid
        WHERE coalesce(pg_partition_root(g.tgrelid), g.tgrelid) = t.oid AND NOT g.tgisinternal AND g.tgtype & 8 <> 0)
FROM pg_class t
WHERE t.relnamespace = 'public'::regnamespace AND t.relkind IN ('r', 'p', 'm', 'f') AND NOT t.relispartition AND t.relname <> 'organization'`

// purgeReferences reads the foreign keys between two tables. One of a table to
// itself counts only when it refuses to delete a row before the rows that name it.
const purgeReferences = `SELECT c.relname::text, p.relname::text FROM pg_constraint k
JOIN pg_class c ON c.oid = coalesce(pg_partition_root(k.conrelid), k.conrelid)
JOIN pg_class p ON p.oid = coalesce(pg_partition_root(k.confrelid), k.confrelid)
WHERE k.contype = 'f' AND c.relnamespace = 'public'::regnamespace AND p.relnamespace = 'public'::regnamespace
    AND 'organization' NOT IN (c.relname, p.relname) AND (c.oid <> p.oid OR k.confdeltype IN ('a', 'r'))`

// purgeGraph is what the catalog says about the tables.
type purgeGraph struct {
	after    map[string][]string // every table, with those whose rows go after its rows
	named    []string            // the tables whose rows go by their org_id
	refusing []string            // the tables that may refuse a deletion
}

// PurgeOrder returns the tables with rows of organizations, those of modules too,
// in the order in which the rows of one organization can go: children before their
// parents. batches are the tables to empty. last are those that may refuse while
// the organization is there, and what they hang on: they go with its row. It fails
// when a foreign key leads back to its table or nobody decided about a table.
func PurgeOrder(ctx context.Context, tx pgx.Tx) (batches, last []string, err error) {
	g, err := readPurgeGraph(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	order, err := g.order()
	if err != nil {
		return nil, nil, err
	}
	kept := g.kept()
	for _, table := range order {
		switch {
		case !slices.Contains(g.named, table):
		case kept[table]:
			last = append(last, table)
		default:
			batches = append(batches, table)
		}
	}
	return batches, last, nil
}

func readPurgeGraph(ctx context.Context, tx pgx.Tx) (*purgeGraph, error) {
	g := &purgeGraph{after: map[string][]string{}}
	rows, err := tx.Query(ctx, purgeTables)
	if err != nil {
		return nil, fmt.Errorf("orglife: purge order: %w", err)
	}
	var (
		table, parent string
		named, seen   bool
		functions     []string
	)
	if _, err = pgx.ForEachRow(rows, []any{&table, &named, &seen, &functions}, func() error {
		return g.add(table, named, seen, functions)
	}); err != nil {
		return nil, fmt.Errorf("orglife: purge order: %w", err)
	}
	if rows, err = tx.Query(ctx, purgeReferences); err != nil {
		return nil, fmt.Errorf("orglife: purge order: %w", err)
	}
	if _, err = pgx.ForEachRow(rows, []any{&table, &parent}, func() error {
		g.after[table] = append(g.after[table], parent)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("orglife: purge order: %w", err)
	}
	return g, nil
}

// add takes in a table with the functions of its triggers.
func (g *purgeGraph) add(table string, named, seen bool, functions []string) error {
	if _, ok := g.after[table]; !ok {
		g.after[table] = nil // a table without references has its place in the order too
	}
	if named && unpurged[table] == "" {
		if !seen {
			return fmt.Errorf("nobody decided how the rows of %s go", table)
		}
		g.named = append(g.named, table)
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
	return nil
}

// order returns all tables, each before those that go after it.
func (g *purgeGraph) order() ([]string, error) {
	var out []string
	left := maps.Clone(g.after)
	for len(left) > 0 {
		waiting := map[string]bool{}
		for _, tables := range left {
			for _, t := range tables {
				waiting[t] = true
			}
		}
		done := len(out)
		for _, t := range slices.Sorted(maps.Keys(left)) {
			if !waiting[t] {
				out = append(out, t)
				delete(left, t)
			}
		}
		if len(out) == done {
			// the cycle and what it references
			return nil, fmt.Errorf("orglife: fk cycle: %s", strings.Join(slices.Sorted(maps.Keys(left)), ", "))
		}
	}
	return out, nil
}

// kept are the tables that may refuse and all that go after them: deleting a
// parent would delete their rows.
func (g *purgeGraph) kept() map[string]bool {
	out := map[string]bool{}
	todo := slices.Clone(g.refusing)
	for len(todo) > 0 {
		table := todo[0]
		todo = todo[1:]
		if !out[table] {
			out[table] = true
			todo = append(todo, g.after[table]...)
		}
	}
	return out
}
