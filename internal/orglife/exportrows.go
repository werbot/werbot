package orglife

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// eventTables are the tables with a file for each month, by their directory.
var eventTables = map[string]string{"audit": "audit_event", "queries": "query_event"}

// readLong lets a transaction read a table that takes longer than the
// statement_timeout of the pool, and writes every time in UTC.
const readLong = "SELECT set_config('statement_timeout', '0', true), set_config('TimeZone', 'UTC', true)"

// writeRows adds to a what the database has of the organization orgID: a file for
// each table of organizations, for organization and for users, and one for each
// month (UTC) with audit events or queries. exportcolumns.go says what is left
// out.
//
// The rows go through one at a time. Each table and each day of events has a
// transaction of its own, so none is open for the whole export and holds back
// vacuum; the files are therefore not of one moment.
func writeRows(ctx context.Context, pool *pgxpool.Pool, a *archive, orgID uuid.UUID) error {
	r := &rowReader{pool: pool, org: orgID}
	columns, err := r.columns(ctx)
	if err != nil {
		return err
	}
	for _, dir := range slices.Sorted(maps.Keys(eventTables)) {
		table := eventTables[dir]
		if err := r.writeEvents(ctx, a, dir, table, columns[table]); err != nil {
			return err
		}
		delete(columns, table)
	}
	statements := map[string]string{
		"organization": exportSQL("organization", organizationColumns, "t.id = $1"),
		"users": exportSQL("users", userColumns,
			"EXISTS (SELECT 1 FROM membership m WHERE m.user_id = t.id AND m.org_id = $1 AND m.support_request_id IS NULL)"),
	}
	for table, list := range columns {
		statements[table] = exportSQL(table, list, "t.org_id = $1")
	}
	for _, table := range slices.Sorted(maps.Keys(statements)) {
		if err := a.add("tables/"+table+".ndjson", func(w io.Writer) error {
			return r.tx(ctx, func(tx pgx.Tx) error { return copyRows(ctx, tx, w, statements[table], orgID) })
		}); err != nil {
			return err
		}
	}
	return nil
}

// exportSQL selects the rows of table t that where finds, each as one JSON
// object. It names the columns: one that a migration adds after they were read
// is not in the export.
func exportSQL(table string, columns []string, where string) string {
	return "SELECT to_jsonb(r)::text FROM (SELECT " + strings.Join(columns, ", ") +
		" FROM " + pgx.Identifier{table}.Sanitize() + " t WHERE " + where + ") r"
}

type rowReader struct {
	pool *pgxpool.Pool
	org  uuid.UUID
}

// tx runs fn in a read-only transaction of the organization. Every statement
// names the organization too: row-level security is the second bound.
func (r *rowReader) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return dbx.InOrgReadOnly(ctx, r.pool, r.org, uuid.Nil, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, readLong); err != nil {
			return err
		}
		return fn(tx)
	})
}

// columns are the exported columns of every table of organizations. The log
// names those without a decision, and the export goes on without them: a refusal
// would take the export from every organization, and none of them could change it.
func (r *rowReader) columns(ctx context.Context) (map[string][]string, error) {
	var all []ExportColumn
	if err := r.tx(ctx, func(tx pgx.Tx) (err error) {
		all, err = ExportColumns(ctx, tx)
		return err
	}); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	var undecided []string
	for _, c := range all {
		switch {
		case c.Exported:
			out[c.Table] = append(out[c.Table], c.sql())
		case c.Undecided:
			undecided = append(undecided, c.String())
		}
	}
	if undecided != nil {
		slog.WarnContext(ctx, "export leaves columns out: nobody decided whether they hold a secret", "org_id", r.org, "columns", undecided)
	}
	return out, nil
}

// writeEvents adds a file dir/<YYYY-MM>.ndjson for each month (UTC) in which
// table has a row. It is empty if retention deletes the last rows of the month
// between two transactions.
func (r *rowReader) writeEvents(ctx context.Context, a *archive, dir, table string, columns []string) error {
	if len(columns) == 0 {
		return fmt.Errorf("orglife: export: %s is not a table of organizations", table)
	}
	query := exportSQL(table, columns, "t.org_id = $1 AND t.created_at >= $2 AND t.created_at < $3 ORDER BY t.created_at, t.id")
	var day time.Time
	if err := r.tx(ctx, func(tx pgx.Tx) (err error) {
		day, err = r.nextDay(ctx, tx, table, day)
		return err
	}); err != nil {
		return fmt.Errorf("orglife: export %s: %w", table, err)
	}
	for !day.IsZero() {
		month := day.Format("2006-01")
		if err := a.add(dir+"/"+month+".ndjson", func(w io.Writer) error {
			for day.Format("2006-01") == month {
				if err := r.tx(ctx, func(tx pgx.Tx) (err error) {
					end := day.AddDate(0, 0, 1)
					if err = copyRows(ctx, tx, w, query, r.org, day, end); err == nil {
						day, err = r.nextDay(ctx, tx, table, end)
					}
					return err
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// nextDay is the first day (UTC) with a row of table, looking from from on; zero
// without one. So a day without events costs nothing and its month has no file.
func (r *rowReader) nextDay(ctx context.Context, tx pgx.Tx, table string, from time.Time) (time.Time, error) {
	var at *time.Time
	err := tx.QueryRow(ctx, "SELECT min(created_at) FROM "+table+" WHERE org_id = $1 AND created_at >= $2", r.org, from).Scan(&at)
	if err != nil || at == nil {
		return time.Time{}, err
	}
	return at.UTC().Truncate(24 * time.Hour), nil
}

// copyRows writes the one text column of the rows of query to w, a line each.
func copyRows(ctx context.Context, tx pgx.Tx, w io.Writer, query string, args ...any) error {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		for _, b := range [][]byte{rows.RawValues()[0], []byte("\n")} {
			if _, err := w.Write(b); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}
