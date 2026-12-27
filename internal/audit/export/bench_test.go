package export_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/audit/ocsf"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// BenchmarkExportWebhook exports 10 000 audit events as OCSF to a loopback
// webhook and reports events/s (L6 baseline: at least 2 000).
func BenchmarkExportWebhook(b *testing.B) { benchmarkExport(b, false) }

// BenchmarkExportWebhookMoved is BenchmarkExportWebhook on a database that has
// moved from a cluster with a higher counter (audit.KeepOrder).
func BenchmarkExportWebhookMoved(b *testing.B) { benchmarkExport(b, true) }

func benchmarkExport(b *testing.B, moved bool) {
	const events = 10_000
	pool, _ := dbtest.New(b)
	sys := dbtest.SystemPool(b, pool)
	ctx := b.Context()
	org := dbtest.Org(b, pool)
	var got atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var batch []json.RawMessage
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &batch)
		got.Add(int64(len(batch)))
	}))
	b.Cleanup(srv.Close)
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	if err != nil {
		b.Fatal(err)
	}
	keys, err := orgkey.New(ctx, pool, box)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(keys.Close)
	secret, _ := json.Marshal(export.Secret{Current: export.NewWebhookSecret()})
	ct, kid, err := keys.Seal(ctx, org, secret)
	if err != nil {
		b.Fatal(err)
	}
	var sink uuid.UUID
	if err := sys.QueryRow(ctx, `INSERT INTO audit_sink (org_id, name, kind, format, categories, config, secret_ciphertext, key_id)
		VALUES ($1, 'bench', 'webhook', 'ocsf', '{audit,sessions}', jsonb_build_object('url', $2::text), $3, $4) RETURNING id`,
		org, srv.URL, ct, kid).Scan(&sink); err != nil {
		b.Fatal(err)
	}
	if _, err := sys.Exec(ctx, `INSERT INTO audit_event (org_id, actor_kind, action, target_type, target_id, data)
		SELECT $1, 'system', 'member.invite', 'user', g::text, jsonb_build_object('role', 'member', 'n', g)
		FROM generate_series(1, $2::int) g`, org, events); err != nil {
		b.Fatal(err)
	}
	if moved {
		if _, err := sys.Exec(ctx, "UPDATE audit_event SET xid = '1000000000'"); err != nil {
			b.Fatal(err)
		}
		if err := audit.KeepOrder(ctx, pool, "other"); err != nil {
			b.Fatal(err)
		}
	}
	deps := export.Deps{Pool: pool, Keys: keys, Logger: slog.New(slog.DiscardHandler), Formats: map[string]export.Format{
		"ocsf": func(n export.Native, c *export.Chain) (export.Record, error) { return ocsf.Map(n, c, "bench") },
	}}

	for b.Loop() {
		if _, err := sys.Exec(ctx, `UPDATE audit_sink SET cursor_xid = '1', cursor_id = '00000000-0000-0000-0000-000000000000',
			chain_hash = NULL, chain_event_id = NULL WHERE id = $1`, sink); err != nil {
			b.Fatal(err)
		}
		got.Store(0)
		for got.Load() < events { // an open transaction elsewhere may hold the events back
			if err := export.Run(ctx, deps, org, sink); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportMetric(float64(events*b.N)/b.Elapsed().Seconds(), "events/s")
}
