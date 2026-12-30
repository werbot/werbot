package dbtest

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

const keysWithoutOrg = `SELECT c.relname || '.' || (SELECT string_agg(a.attname, ',' ORDER BY u.n)
		FROM unnest(k.conkey) WITH ORDINALITY u (num, n) JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = u.num)
	|| ' -> ' || p.relname
FROM pg_constraint k
JOIN pg_class c ON c.oid = k.conrelid
JOIN pg_class p ON p.oid = k.confrelid
JOIN pg_attribute co ON co.attrelid = c.oid AND co.attname = 'org_id'
JOIN pg_attribute po ON po.attrelid = p.oid AND po.attname = 'org_id'
WHERE k.contype = 'f' AND c.relnamespace = 'public'::regnamespace
	AND NOT EXISTS (SELECT 1 FROM unnest(k.conkey, k.confkey) u (col, ref) WHERE u.col = co.attnum AND u.ref = po.attnum)
ORDER BY 1`

// KeysWithoutOrg lists, as "table.columns -> table", the foreign keys between two tables
// with an org_id that do not have org_id on both sides at the same position.
func KeysWithoutOrg(t testing.TB, tx pgx.Tx) []string {
	t.Helper()
	rows, _ := tx.Query(context.Background(), keysWithoutOrg)
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("dbtest: keys without org_id: %v", err)
	}
	return keys
}
