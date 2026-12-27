package audit

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// KeepOrder makes the numbers of new events higher than every stored one. The export reads
// in the order of these numbers and only up to the oldest running transaction. They are
// transaction numbers of PostgreSQL plus installation.xid_offset, and a cluster to which the
// database has moved counts from the start again: then the offset grows.
//
// It runs at the start of a server, before it writes an event, under db.BootstrapLock.
// cluster is the number of the cluster, "": it cannot be read. On the cluster of the last
// start only the organizations with a sink are searched, for a counter that went back; on
// another or an unknown one all are, as a sink may be created later.
//
// The change locks the events and the sinks, so it is repeated like EnsurePartitions when an
// export holds them for too long, and after a deadlock with a retention, which reads the events
// before the sinks.
func KeepOrder(ctx context.Context, pool *pgxpool.Pool, cluster string) error {
	err := retryLocks(func() error {
		return dbx.System(ctx, pool, dbx.ReasonInstance, func(tx pgx.Tx) error { return keepOrder(ctx, tx, cluster) })
	})
	if err != nil {
		return fmt.Errorf("order of the audit export: %w", err)
	}
	return nil
}

func keepOrder(ctx context.Context, tx pgx.Tx, cluster string) error {
	// The default of the column counts: the data of a dump can be in other tables.
	differs, err := tx.Exec(ctx, `
		UPDATE installation i SET xid_offset = d.n
		FROM (SELECT coalesce(substring(pg_get_expr(d.adbin, d.adrelid) FROM '\+ ''?(\d+)'), '0')::bigint AS n
			FROM pg_attrdef d JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
			WHERE d.adrelid = 'audit_event'::regclass AND a.attname = 'xid') d
		WHERE i.xid_offset <> d.n`)
	if err != nil {
		return err
	}
	var known bool
	if err := tx.QueryRow(ctx, "SELECT coalesce(xid_cluster = nullif($1, ''), false) FROM installation", cluster).Scan(&known); err != nil {
		return err
	}
	known = known && differs.RowsAffected() == 0
	n, err := searchNumbers(ctx, tx, !known)
	if err == nil && known && n.highest > n.next {
		n, err = searchNumbers(ctx, tx, true)
	}
	if err == nil && n.highest > n.next {
		err = raiseOffset(ctx, tx, n)
	}
	if err != nil {
		return err
	}
	if known || cluster == "" {
		return nil
	}
	_, err = tx.Exec(ctx, "UPDATE installation SET xid_cluster = $1", cluster)
	return err
}

// numbers compares the stored numbers with those of the cluster, which have the offset.
type numbers struct {
	oldest  int64      // of the oldest running transaction, without the offset
	next    int64      // of the next transaction; a stored one above it is not of this cluster
	highest int64      // stored in an event or a cursor
	last    *time.Time // the last event above next; nil: none
}

// searchNumbers takes the last event of each organization, every or only those with a sink,
// from the index (org_id, xid, id) of each month.
func searchNumbers(ctx context.Context, tx pgx.Tx, every bool) (n numbers, err error) {
	err = tx.QueryRow(ctx, `
		WITH now AS (
			SELECT pg_snapshot_xmin(s)::text::bigint AS oldest, pg_snapshot_xmax(s)::text::bigint + i.xid_offset AS next
			FROM installation i, pg_current_snapshot() s
		), stored AS (
			SELECT l.xid::text::bigint AS xid, l.created_at
			FROM organization o CROSS JOIN LATERAL (
				(SELECT e.xid, e.created_at FROM audit_event e WHERE e.org_id = o.id ORDER BY e.xid DESC, e.id DESC LIMIT 1)
				UNION ALL
				(SELECT q.xid, q.created_at FROM query_event q WHERE q.org_id = o.id ORDER BY q.xid DESC, q.id DESC LIMIT 1)
			) l
			WHERE $1 OR EXISTS (SELECT 1 FROM audit_sink s WHERE s.org_id = o.id)
			UNION ALL
			SELECT greatest(cursor_xid, query_cursor_xid)::text::bigint, NULL FROM audit_sink
		)
		SELECT now.oldest, now.next, coalesce(max(stored.xid), 0), max(stored.created_at) FILTER (WHERE stored.xid > now.next)
		FROM now LEFT JOIN stored ON true
		GROUP BY now.oldest, now.next`, every).Scan(&n.oldest, &n.next, &n.highest, &n.last)
	return n, err
}

// raiseOffset adds to the offset until the number of every transaction that writes from now
// on is above every stored one. The lock waits for the transactions that have written and
// keeps others out until the end of tx: the statements after it see what those have written,
// and what is written later has the new default. The installation comes first, as in every
// change of it that writes an event, then the sinks, as in an export.
//
// Events after the last one with a number above the counter were written on this cluster
// before KeepOrder, up to the lock. Their numbers are too low, so they get the first new one;
// a sink that was created since then goes on from there.
func raiseOffset(ctx context.Context, tx pgx.Tx, n numbers) error {
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'; SELECT FROM installation FOR UPDATE; SET LOCAL ROLE werbot_owner;
		LOCK TABLE audit_sink, audit_event, query_event IN ACCESS EXCLUSIVE MODE`); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, "SELECT pg_snapshot_xmax(pg_current_snapshot())::text::bigint + xid_offset FROM installation").Scan(&n.next); err != nil {
		return err
	}
	first := max(n.highest, n.next) + 1
	offset := first - n.oldest
	if _, err := tx.Exec(ctx, fmt.Sprintf(`
		ALTER TABLE audit_event ALTER COLUMN xid SET DEFAULT (pg_current_xact_id()::text::bigint + %[1]d)::text::xid8;
		ALTER TABLE query_event ALTER COLUMN xid SET DEFAULT (pg_current_xact_id()::text::bigint + %[1]d)::text::xid8;
		ALTER TABLE audit_sink ALTER COLUMN cursor_xid SET DEFAULT (pg_snapshot_xmin(pg_current_snapshot())::text::bigint + %[1]d)::text::xid8,
			ALTER COLUMN query_cursor_xid SET DEFAULT (pg_snapshot_xmin(pg_current_snapshot())::text::bigint + %[1]d)::text::xid8;
		SET LOCAL ROLE werbot_system;
		UPDATE installation SET xid_offset = %[1]d`, offset)); err != nil {
		return err
	}
	for _, sql := range []string{
		`UPDATE audit_event SET xid = $1::bigint::text::xid8
			WHERE org_id IS NOT NULL AND created_at > coalesce($3, '-infinity'::timestamptz) AND xid <= $2::bigint::text::xid8`,
		`UPDATE query_event SET xid = $1::bigint::text::xid8
			WHERE created_at > coalesce($3, '-infinity'::timestamptz) AND xid <= $2::bigint::text::xid8`,
		`UPDATE audit_sink SET cursor_xid = $1::bigint::text::xid8, cursor_id = DEFAULT, query_cursor_xid = $1::bigint::text::xid8, query_cursor_id = DEFAULT
			WHERE created_at > coalesce($3, '-infinity'::timestamptz) AND cursor_xid <= $2::bigint::text::xid8`,
	} {
		if _, err := tx.Exec(ctx, sql, first, n.next, n.last); err != nil {
			return err
		}
	}
	slog.InfoContext(ctx, "the audit export goes on from another counter of PostgreSQL", "offset", offset)
	return nil
}
