package audit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk/recordings"
)

// monthTable is a monthly table of audit_event or query_event. Names are
// matched by it before they are put in SQL.
var monthTable = regexp.MustCompile(`^(audit_event|query_event)_(\d{6})$`)

// Retention drops the monthly partitions of audit_event and query_event that
// ended at least the retention ago (WERBOT_AUDIT_RETENTION), whole UTC months
// only, and tells every sink what it had not delivered (export.gap).
//
// Ruling C12: dropping an attached partition takes ACCESS EXCLUSIVE on the
// parent and would queue every audit write behind the open export
// transactions. Each partition is therefore detached concurrently first
// (writers never wait) and only the detached table is dropped.
type Retention struct {
	pool      *pgxpool.Pool
	retention time.Duration
	holds     func(context.Context) ([]recordings.Window, error)
	logger    *slog.Logger
}

// NewRetention returns the retention of pool; retention 0 keeps everything.
// holds returns the legal hold windows of every organization: a month that
// intersects one is kept, the tables being shared; nil has no windows.
func NewRetention(pool *pgxpool.Pool, retention time.Duration, holds func(context.Context) ([]recordings.Window, error), logger *slog.Logger) *Retention {
	return &Retention{pool: pool, retention: retention, holds: holds, logger: logger}
}

// organizationLockTimeout bounds every wait of retention for a lock: the
// month tables keep their FK to organization, so the end of a detach and the
// drop lock organization, and every writer of it (and, for the drop, every
// audit write) queues behind the wait (Ruling T9-c).
const organizationLockTimeout = "1s"

// Run drops every monthly table that ended at or before now - retention and
// intersects no hold window; when the windows cannot be read it drops
// nothing. It also finishes the tables an interrupted run left
// detach-pending or detached (Ruling G6).
func (r *Retention) Run(ctx context.Context, now time.Time) error {
	if r.retention == 0 {
		return nil
	}
	var windows []recordings.Window
	if r.holds != nil {
		var err error
		if windows, err = r.holds(ctx); err != nil {
			return fmt.Errorf("audit retention: hold windows: %w", err)
		}
	}
	var tables []string
	if err := dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		tables, err = dbq.New(tx).ListMonthTables(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("audit retention: %w", err)
	}
	cutoff := now.Add(-r.retention)
	for _, name := range tables {
		parent, end, ok := monthEnd(name)
		if !ok || end.After(cutoff) {
			continue
		}
		if held(windows, end.AddDate(0, -1, 0), end) {
			r.logger.Info("audit retention: partition kept for a legal hold", "table", name)
			continue
		}
		if err := r.drop(ctx, parent, name); err != nil {
			return fmt.Errorf("audit retention: %s: %w", name, err)
		}
		r.logger.Info("audit retention: partition dropped", "table", name)
	}
	return nil
}

// held reports whether a window intersects the month [start, end); a zero
// From (the earliest time) or To is an open bound.
func held(windows []recordings.Window, start, end time.Time) bool {
	return slices.ContainsFunc(windows, func(w recordings.Window) bool {
		return w.From.Before(end) && (w.To.IsZero() || w.To.After(start))
	})
}

// monthEnd returns the parent of a monthly table and the end of its month.
func monthEnd(name string) (parent string, end time.Time, ok bool) {
	m := monthTable.FindStringSubmatch(name)
	if m == nil {
		return "", time.Time{}, false
	}
	start, err := time.Parse("200601", m[2])
	if err != nil {
		return "", time.Time{}, false
	}
	return m[1], start.AddDate(0, 1, 0), true
}

// drop reads every sink's cursors, detaches the table, then in one
// transaction writes the gaps and drops it (Rulings C12, G6). The cursors are
// read once, before the detach: a delivery after it can only make a count
// larger, so every count is an upper bound, retries included (Ruling T9-c).
func (r *Retention) drop(ctx context.Context, parent, name string) error {
	var sinks []dbq.ListSinkCursorsRow
	if err := dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		sinks, err = dbq.New(tx).ListSinkCursors(ctx)
		return err
	}); err != nil {
		return err
	}
	if err := retryLock(ctx, func() error { return r.detach(ctx, parent, name) }); err != nil {
		return err
	}
	stream := export.StreamAudit
	if parent == "query_event" {
		stream = export.StreamQueries
	}
	return retryLock(ctx, func() error {
		return dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+organizationLockTimeout+"'"); err != nil {
				return err
			}
			// As werbot_system: system_all lets writeGaps read the table
			// under FORCE ROW LEVEL SECURITY, and the drop goes through the
			// SECURITY DEFINER function (Ruling C8).
			if err := writeGaps(ctx, tx, name, stream, sinks); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "SELECT werbot_drop_month_partition($1)", name)
			return err
		})
	})
}

// detach detaches an attached partition, or finishes an interrupted detach;
// a detached table is left as it is.
func (r *Retention) detach(ctx context.Context, parent, name string) error {
	// Ruling R13: DETACH … CONCURRENTLY cannot run in a transaction block, so
	// it is the one statement outside dbx (system work, ReasonRetention). Its
	// own connection carries the lock timeout as a session setting and runs
	// as werbot_owner, the owner of the parent (Ruling C8); it reads no rows.
	cfg := r.pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["lock_timeout"] = organizationLockTimeout
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, "SET ROLE werbot_owner"); err != nil {
		return err
	}
	pending, err := dbq.New(conn).DetachPending(ctx, name)
	if err != nil || len(pending) == 0 {
		return err
	}
	mode := " CONCURRENTLY"
	if pending[0] {
		mode = " FINALIZE"
	}
	_, err = conn.Exec(ctx, "ALTER TABLE "+pgx.Identifier{parent}.Sanitize()+
		" DETACH PARTITION "+pgx.Identifier{name}.Sanitize()+mode)
	return err
}

// retryLock runs fn again after a lock timeout, waiting 100 ms doubling up to
// 5 s, until it succeeds, fails otherwise or ctx ends.
func retryLock(ctx context.Context, fn func() error) error {
	wait := 100 * time.Millisecond
	for {
		err := fn()
		if !isLockTimeout(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(wait):
		}
		wait = min(2*wait, 5*time.Second)
	}
}

// gap is the undelivered events of one sink in one table.
type gap struct {
	count    int64
	from, to time.Time
}

// writeGaps writes export.gap for every sink when table holds events of its
// categories after its cursor of stream. Every sink is counted before the
// first write: the write assigns the transaction an xid, which would hold
// back the export of every sink while the remaining scans run.
func writeGaps(ctx context.Context, tx pgx.Tx, table string, stream export.Stream, sinks []dbq.ListSinkCursorsRow) error {
	gaps := make([]gap, len(sinks))
	for i, s := range sinks {
		var err error
		if gaps[i], err = countUndelivered(ctx, tx, table, stream, s); err != nil {
			return err
		}
	}
	for i, s := range sinks {
		g := gaps[i]
		if g.count == 0 {
			continue
		}
		if err := auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &s.OrgID, ActorKind: "system", Action: "export.gap", TargetType: "audit_sink", TargetID: s.ID.String(),
			Data: map[string]any{"sink_id": s.ID, "stream": stream, "from": g.from, "to": g.to, "count": g.count},
		}); err != nil {
			return err
		}
	}
	return nil
}

// countUndelivered counts the events of s's organization in table after its
// cursor of stream, by action or kind, and keeps those of its categories.
func countUndelivered(ctx context.Context, tx pgx.Tx, table string, stream export.Stream, s dbq.ListSinkCursorsRow) (gap, error) {
	name, xid, id := "action", s.CursorXid, s.CursorID
	if stream == export.StreamQueries {
		name, xid, id = "kind", s.QueryCursorXid, s.QueryCursorID
	}
	rows, err := tx.Query(ctx, "SELECT "+name+", count(*), min(created_at), max(created_at) FROM "+
		pgx.Identifier{table}.Sanitize()+" WHERE org_id = $1 AND (xid, id) > ($2::xid8, $3::uuid) GROUP BY "+name,
		s.OrgID, xid, id)
	if err != nil {
		return gap{}, err
	}
	var g gap
	var n string
	var c int64
	var from, to time.Time
	_, err = pgx.ForEachRow(rows, []any{&n, &c, &from, &to}, func() error {
		if slices.Contains(s.Categories, export.CategoryOf(stream, n)) {
			g.add(c, from.UTC(), to.UTC())
		}
		return nil
	})
	return g, err
}

func (g *gap) add(count int64, from, to time.Time) {
	if g.count == 0 || from.Before(g.from) {
		g.from = from
	}
	if to.After(g.to) {
		g.to = to
	}
	g.count += count
}
