package audit

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/auditlog"
)

// gap is the undelivered events of one sink in one table.
type gap struct {
	count    int64
	from, to time.Time
}

// writeGaps writes export.gap for every sink when table holds events of its
// categories after its cursor of stream and created before the time given.
// Every sink is counted before the first write: the write assigns the
// transaction an xid, which would hold back the export of every sink while the
// remaining scans run.
func writeGaps(ctx context.Context, tx pgx.Tx, table string, stream export.Stream, before time.Time, sinks []dbq.ListSinkCursorsRow) error {
	gaps := make([]gap, len(sinks))
	for i, s := range sinks {
		var err error
		if gaps[i], err = countUndelivered(ctx, tx, table, stream, before, s); err != nil {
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
// cursor of stream and created before the time given, by action or kind, and
// keeps those of its categories.
func countUndelivered(ctx context.Context, tx pgx.Tx, table string, stream export.Stream, before time.Time, s dbq.ListSinkCursorsRow) (gap, error) {
	name, xid, id := "action", s.CursorXid, s.CursorID
	if stream == export.StreamQueries {
		name, xid, id = "kind", s.QueryCursorXid, s.QueryCursorID
	}
	rows, err := tx.Query(ctx, "SELECT "+name+", count(*), min(created_at), max(created_at) FROM "+
		pgx.Identifier{table}.Sanitize()+" WHERE org_id = $1 AND (xid, id) > ($2::xid8, $3::uuid) AND created_at < $4 GROUP BY "+name,
		s.OrgID, xid, id, before)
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
