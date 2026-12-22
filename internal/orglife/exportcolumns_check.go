package orglife

import (
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// What the tests of modules ask through pkg/werbot/werbottest. An export uses
// neither of these two.

// StaleExportDecisions returns the decisions of exportcolumns.go and
// exportcolumns_ee.go that change nothing about columns, the answer of
// ExportColumns: the column is gone, or is treated the same without them.
func StaleExportDecisions(columns []ExportColumn) (stale []string) {
	known := map[string]ExportColumn{}
	for _, c := range columns {
		known[c.String()] = c
	}
	check := func(name string, used func(ExportColumn) bool) {
		if c, ok := known[name]; !ok || !used(c) {
			stale = append(stale, name)
		}
	}
	for name := range unexportedColumns {
		check(name, func(c ExportColumn) bool { return !unexportedNames.MatchString(c.Name) })
	}
	for name := range harmlessColumns {
		check(name, func(c ExportColumn) bool { return c.Exported && c.doubtful() })
	}
	for name := range cleanedColumns {
		check(name, func(c ExportColumn) bool { return c.Exported })
	}
	for name, s := range settings {
		check(name, func(c ExportColumn) bool { return c.Exported && known[c.Table+"."+s.kind].Exported })
	}
	slices.Sort(stale)
	return stale
}

// ExportedRows returns the rows of the organization org as an export writes
// them, one JSON object per line, by table.
func ExportedRows(ctx context.Context, pool *pgxpool.Pool, org uuid.UUID) (map[string]string, error) {
	r := &rowReader{pool: pool, org: org}
	columns, err := r.columns(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	err = r.tx(ctx, func(tx pgx.Tx) error {
		for table, list := range columns {
			var b strings.Builder
			if err := copyRows(ctx, tx, &b, exportSQL(table, list, "t.org_id = $1"), org); err != nil {
				return err
			}
			out[table] = b.String()
		}
		return nil
	})
	return out, err
}
