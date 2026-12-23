package orglife

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// purgeBatch is how many rows go in one transaction: short enough for
// statement_timeout and for the locks that others wait for.
const purgeBatch = 10_000

// PurgeTables deletes the rows of the organization org for good, table by table in
// the order of PurgeOrder but for those of leave, and returns how many. What it
// leaves goes with the row of the organization. It can be stopped at any time and called again. It asks
// nobody: the caller has read the state of the organization and its legal holds, and
// that no key of the installation needs its key store (unpurged).
func PurgeTables(ctx context.Context, pool *pgxpool.Pool, org uuid.UUID, leave ...string) (int64, error) {
	var tables []string
	if err := dbx.System(ctx, pool, dbx.ReasonPurge, func(tx pgx.Tx) (err error) {
		tables, _, err = PurgeOrder(ctx, tx)
		return err
	}); err != nil {
		return 0, err
	}
	var total int64
	for _, table := range tables {
		if slices.Contains(leave, table) {
			continue
		}
		n, err := purgeRows(ctx, pool, org, table, purgeBatch)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// purgeRows deletes the rows of org in table, batch rows in a transaction, until
// one finds none, and returns how many. A partition has its own ctids, so tableoid
// goes with them. When statement_timeout stops a batch, the next ones are smaller:
// each row can cost a search in every table that references it.
func purgeRows(ctx context.Context, pool *pgxpool.Pool, org uuid.UUID, table string, batch int) (int64, error) {
	sql := fmt.Sprintf(`DELETE FROM %[1]s WHERE org_id = $1
		AND (tableoid, ctid) IN (SELECT tableoid, ctid FROM %[1]s WHERE org_id = $1 LIMIT $2)`, pgx.Identifier{"public", table}.Sanitize())
	var total int64
	for {
		var n int64
		err := dbx.System(ctx, pool, dbx.ReasonPurge, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, sql, org, batch)
			n = tag.RowsAffected()
			return err
		})
		switch pgErr, ok := errors.AsType[*pgconn.PgError](err); {
		case ok && pgErr.Code == "57014" && batch > 1: // statement_timeout
			batch = max(batch/10, 1)
			continue
		case err != nil:
			return total, fmt.Errorf("orglife: purge %s: %w", table, err)
		case n == 0:
			return total, nil
		}
		total += n
	}
}
