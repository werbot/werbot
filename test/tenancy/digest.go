package tenancy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// digestTables lists the tables of public with an org_id or user_id column
// (partitions are read through their parent) and which of the two they have.
const digestTables = `SELECT c.relname::text, bool_or(a.attname = 'org_id'), bool_or(a.attname = 'user_id')
	FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		AND a.attname IN ('org_id', 'user_id') AND NOT a.attisdropped
	GROUP BY c.relname ORDER BY c.relname`

// members are the users of the organization $1.
const members = "(SELECT user_id FROM membership WHERE org_id = $1)"

// Digest is the md5 of the rows of organization org by table, read through
// sys (werbot_system): its organization row, its members' users rows, every
// row with its org_id, its members' rows without an organization (org_id
// NULL or no org_id column) and its River jobs (args org_id).
func Digest(t testing.TB, sys *pgxpool.Pool, org uuid.UUID) map[string]string {
	t.Helper()
	ctx := t.Context()
	where := [][2]string{{"organization", "id = $1"}, {"users", "id IN " + members},
		// orglife.reseal: the server looks for work once at its start, which can be late on a busy host
		{"river_job", "args->>'org_id' = $1::uuid::text AND kind <> 'orglife.reseal'"}}
	rows, err := sys.Query(ctx, digestTables)
	require.NoError(t, err)
	var name string
	var hasOrg, hasUser bool
	_, err = pgx.ForEachRow(rows, []any{&name, &hasOrg, &hasUser}, func() error {
		where = append(where, [2]string{name, rowsOf(hasOrg, hasUser)})
		return nil
	})
	require.NoError(t, err)
	b := &pgx.Batch{}
	for _, w := range where {
		b.Queue("SELECT coalesce(md5(string_agg(ROW(d.*)::text, ',' ORDER BY ROW(d.*)::text)), '') FROM "+
			pgx.Identifier{w[0]}.Sanitize()+" d WHERE "+w[1], org)
	}
	br := sys.SendBatch(ctx, b)
	defer func() { _ = br.Close() }()
	out := make(map[string]string, len(where))
	for _, w := range where {
		var sum string
		require.NoError(t, br.QueryRow().Scan(&sum), "tenancy: digest of %s", w[0])
		out[w[0]] = sum
	}
	return out
}

// rowsOf is the condition on the organization's rows of a table with an
// org_id column (hasOrg), a user_id column (hasUser) or both.
func rowsOf(hasOrg, hasUser bool) string {
	switch {
	case hasOrg && hasUser:
		return "org_id = $1 OR (org_id IS NULL AND user_id IN " + members + ")"
	case hasOrg:
		return "org_id = $1"
	}
	return "user_id IN " + members
}
