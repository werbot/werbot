package dbtest

import (
	"context"
	"maps"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// orgTables lists the tables with an org_id; a partition is read through its parent.
const orgTables = `SELECT c.relname::text FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		AND a.attname = 'org_id' AND NOT a.attisdropped`

// Rows counts the rows of organization org by table, the events among them, and its
// River jobs by kind ("river_job audit.export"); what has none is left out.
func Rows(t testing.TB, pool *pgxpool.Pool, org uuid.UUID) map[string]int {
	t.Helper()
	out := map[string]int{}
	if err := asSystem(pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(context.Background(), orgTables)
		tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		count := func(table, where string) {
			b.Queue("SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()+" WHERE "+where, org).
				QueryRow(func(row pgx.Row) error {
					var n int
					err := row.Scan(&n)
					out[table] = n
					return err
				})
		}
		for _, table := range tables {
			count(table, "org_id = $1")
		}
		b.Queue("SELECT 'river_job ' || kind, count(*) FROM river_job WHERE args->>'org_id' = $1::uuid::text GROUP BY kind", org).
			Query(func(rows pgx.Rows) error {
				var kind string
				var n int
				_, err := pgx.ForEachRow(rows, []any{&kind, &n}, func() error { out[kind] = n; return nil })
				return err
			})
		return tx.SendBatch(context.Background(), b).Close()
	}); err != nil {
		t.Fatalf("dbtest: rows of %s: %v", org, err)
	}
	maps.DeleteFunc(out, func(_ string, n int) bool { return n == 0 })
	return out
}

// Unchanged fails t when the rows of organization org at the end of the test are not
// as many as now.
func Unchanged(t testing.TB, pool *pgxpool.Pool, org uuid.UUID) {
	t.Helper()
	before := Rows(t, pool, org)
	t.Cleanup(func() {
		after := Rows(t, pool, org)
		for table := range changed(before, after) {
			t.Errorf("dbtest: organization %s had %d rows in %s, now %d", org, before[table], table, after[table])
		}
	})
}

// changed are the tables with another number of rows in one of a and b.
func changed(a, b map[string]int) map[string]int {
	out := maps.Clone(a)
	maps.Copy(out, b)
	maps.DeleteFunc(out, func(table string, _ int) bool { return a[table] == b[table] })
	return out
}
