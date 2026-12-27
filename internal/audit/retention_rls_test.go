package audit_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/recordings"
)

// asSystem runs sql as werbot_system and scans its one row into dest, if any.
func asSystem(t *testing.T, pool *pgxpool.Pool, sql string, args []any, dest ...any) {
	t.Helper()
	require.NoError(t, dbx.System(t.Context(), pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
		if len(dest) == 0 {
			_, err := tx.Exec(t.Context(), sql, args...)
			return err
		}
		return tx.QueryRow(t.Context(), sql, args...).Scan(dest...)
	}))
}

// TestRetentionDropsViaFunction: a month past the retention is detached on a
// werbot_owner connection that is closed after use, its undelivered events
// are counted as werbot_system although the table has FORCE ROW LEVEL
// SECURITY, and it is dropped through werbot_drop_month_partition; a month
// in a legal hold window stays (Rulings C8, T1-d).
func TestRetentionDropsViaFunction(t *testing.T) {
	pool, _ := dbtest.New(t)
	asSystem(t, pool, "SELECT werbot_month_partitions('audit_event', '2021-01-15+00', '2021-02-15+00')", nil)
	var forced bool
	asSystem(t, pool, "SELECT relforcerowsecurity FROM pg_class WHERE oid = 'audit_event_202101'::regclass", nil, &forced)
	require.True(t, forced, "control: the month has FORCE ROW LEVEL SECURITY")

	var org, sink uuid.UUID
	asSystem(t, pool, "INSERT INTO organization (name) VALUES ('retention') RETURNING id", nil, &org)
	asSystem(t, pool, `INSERT INTO audit_sink (org_id, name, kind, format, categories, enabled)
		VALUES ($1, 's', 'webhook', 'native', '{audit}', true) RETURNING id`, []any{org}, &sink)
	for _, at := range []string{"2021-01-10+00", "2021-02-10+00"} {
		asSystem(t, pool, "INSERT INTO audit_event (org_id, actor_kind, action, created_at) VALUES ($1, 'system', 'member.invite', $2)", []any{org, at})
	}
	hold := func(context.Context) ([]recordings.Window, error) {
		return []recordings.Window{{From: time.Date(2021, 2, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2021, 2, 20, 0, 0, 0, 0, time.UTC)}}, nil
	}

	r := audit.NewRetention(pool, 720*time.Hour, asHolds(hold), metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	require.NoError(t, r.Run(t.Context(), time.Date(2021, 6, 1, 0, 0, 0, 0, time.UTC)))

	var dropped, kept bool
	asSystem(t, pool, "SELECT to_regclass('audit_event_202101') IS NULL, to_regclass('audit_event_202102') IS NOT NULL", nil, &dropped, &kept)
	assert.True(t, dropped, "January is past the retention")
	assert.True(t, kept, "February is in a hold window")
	var count int64
	asSystem(t, pool, `SELECT coalesce(sum((data->>'count')::bigint), 0) FROM audit_event
		WHERE org_id = $1 AND action = 'export.gap' AND target_id = $2`, []any{org, sink.String()}, &count)
	assert.Equal(t, int64(1), count, "the undelivered January event is counted")

	var backends int32
	asSystem(t, pool, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND usename = session_user", nil, &backends)
	assert.Equal(t, pool.Stat().TotalConns(), backends, "the detach connection is closed")
}
