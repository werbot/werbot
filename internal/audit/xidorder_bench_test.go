package audit_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

func benchExec(b *testing.B, pool *pgxpool.Pool, sql string, args ...any) {
	b.Helper()
	if _, err := pool.Exec(b.Context(), sql, args...); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkKeepOrder is what KeepOrder adds to the start of a server with 10,000
// organizations, 100 of them with a sink, and 36 months with events of each: on the known
// cluster, on one whose number cannot be read, and once after a move. On the same
// database: the lag of the 100 sinks.
func BenchmarkKeepOrder(b *testing.B) {
	pool, _ := dbtest.New(b)
	sys := dbtest.SystemPool(b, pool)
	benchExec(b, sys, "SET statement_timeout = 0")
	benchExec(b, sys, "INSERT INTO organization (name) SELECT 'o' || g FROM generate_series(1, 10000) g")
	for table, columns := range map[string]string{
		"audit_event": "(org_id, created_at, actor_kind, action) SELECT o.id, m, 'system', 'member.invite'",
		"query_event": "(org_id, created_at, session_id, t, kind) SELECT o.id, m, o.id, m, 'query'",
	} {
		benchExec(b, sys, "SELECT werbot_month_partitions($1, now() - interval '35 months', now())", table)
		benchExec(b, sys, "INSERT INTO "+table+" "+columns+" FROM organization o, generate_series(now() - interval '35 months', now(), '1 month') m")
	}
	benchExec(b, sys, `INSERT INTO audit_sink (org_id, name, kind, format, categories)
		SELECT id, 'siem', 'webhook', 'native', '{audit}' FROM organization LIMIT 100`)
	benchExec(b, dbtest.OwnerPool(b, pool), "ANALYZE organization, audit_event, query_event, audit_sink")
	keepOrder := func(b *testing.B, cluster string) {
		if err := audit.KeepOrder(b.Context(), pool, cluster); err != nil {
			b.Fatal(err)
		}
	}
	keepOrder(b, "known")
	for name, cluster := range map[string]string{"known": "known", "unknown": ""} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				keepOrder(b, cluster)
			}
		})
	}
	b.Run("lags", func(b *testing.B) { // what a scrape of the metrics reads
		for b.Loop() {
			if lags, err := export.SinkLags(b.Context(), dbq.New(sys), nil); err != nil || len(lags) != 100 {
				b.Fatal(len(lags), err)
			}
		}
	})
	b.Run("moved", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			benchExec(b, sys, "UPDATE audit_sink SET cursor_xid = (cursor_xid::text::bigint + 1000000000)::text::xid8")
			benchExec(b, sys, `UPDATE audit_event SET xid = (SELECT max(cursor_xid) FROM audit_sink)
				WHERE created_at > now() - interval '1 hour' AND org_id = (SELECT org_id FROM audit_sink LIMIT 1)`)
			b.StartTimer()
			keepOrder(b, "other")
		}
	})
}

// BenchmarkWriteEvents writes an audit event, and 1,000 query events in one statement, with
// the numbers of the cluster and with an offset.
func BenchmarkWriteEvents(b *testing.B) {
	for _, moved := range []string{"in place", "moved"} {
		pool, _ := dbtest.New(b)
		sys := dbtest.SystemPool(b, pool)
		org := dbtest.Org(b, pool)
		if moved == "moved" {
			benchExec(b, sys, "INSERT INTO audit_event (org_id, actor_kind, action, xid) VALUES ($1, 'system', 'member.invite', '1000000000')", org)
			if err := audit.KeepOrder(b.Context(), pool, "other"); err != nil {
				b.Fatal(err)
			}
		}
		for name, write := range map[string]func(tx pgx.Tx) error{
			"audit": func(tx pgx.Tx) error {
				return auditlog.Write(b.Context(), tx, auditlog.Event{OrgID: &org, ActorKind: "system", Action: "member.invite"})
			},
			"queries": func(tx pgx.Tx) error {
				_, err := tx.Exec(b.Context(), `INSERT INTO query_event (org_id, session_id, t, kind, text)
					SELECT $1, $2, now(), 'query', 'SELECT 1' FROM generate_series(1, 1000)`, org, uuid.Nil)
				return err
			},
		} {
			b.Run(name+"/"+moved, func(b *testing.B) {
				for b.Loop() {
					if err := pgx.BeginFunc(b.Context(), sys, write); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
