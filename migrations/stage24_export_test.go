package migrations_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestMigrationsAuditExport: query_event is partitioned by month from the
// current month to +3 with db and the (org_id, xid, id) index; audit_sink
// checks its values, starts both cursors at the current snapshot and keeps a
// sink whose creator is deleted; org_setting.recording_retention is empty or
// at least a day; both go with their organization; 00401–00402 go down to
// 00400 and up again.
func TestMigrationsAuditExport(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	query := func(org uuid.UUID, kind, text string) error {
		_, err := pool.Exec(ctx, `INSERT INTO query_event (org_id, session_id, t, kind, text, db)
			VALUES ($1, gen_random_uuid(), now(), $2, $3, 'app')`, org, kind, text)
		return err
	}
	sink := func(org uuid.UUID, name, kind, format, categories string, secret []byte, keyID any) error {
		_, err := pool.Exec(ctx, `INSERT INTO audit_sink (org_id, name, kind, format, categories, secret_ciphertext, key_id, created_by)
			VALUES ($1, $2, $3, $4, $5::text[], $6, $7, $8)`, org, name, kind, format, categories, secret, keyID, f.AdminID)
		return err
	}
	retention := func(v any) error {
		_, err := pool.Exec(ctx, `INSERT INTO org_setting (org_id, recording_retention) VALUES ($1, $2::interval)
			ON CONFLICT (org_id) DO UPDATE SET recording_retention = EXCLUDED.recording_retention`, f.OrgID, v)
		return err
	}

	t.Run("query_event", func(t *testing.T) {
		assert.Equal(t, "p", relkind(t, pool, "query_event"))
		assert.Equal(t, monthNames("query_event", time.Now(), 3), partitions(t, pool, "query_event"))
		assert.Equal(t, map[string]string{
			"query_event_pkey":        "CREATE UNIQUE INDEX query_event_pkey ON public.query_event USING btree (id, created_at)",
			"query_event_org_xid_idx": "CREATE INDEX query_event_org_xid_idx ON public.query_event USING btree (org_id, xid, id)",
			// 00700 (stage 39) adds the decision history index; dbtest migrates to HEAD.
			"query_event_org_created_idx": "CREATE INDEX query_event_org_created_idx ON public.query_event USING btree (org_id, created_at DESC)",
			// 00721 (stage 40) adds the session events index.
			"query_event_org_session_idx": "CREATE INDEX query_event_org_session_idx ON public.query_event USING btree (org_id, session_id, t)",
		}, tableIndexes(t, pool, "query_event"))

		pgCode(t, query(f.OrgID, "", "SELECT 1"), "23514")
		pgCode(t, query(f.OrgID, "query", strings.Repeat("x", 4097)), "23514")
		require.NoError(t, query(f.OrgID, "query", strings.Repeat("я", 2048)), "4096 bytes fit") // no FK on session_id
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM query_event WHERE db = 'app' AND xid > '0'::xid8
			AND classes = '{}' AND tables = '{}' AND decision = '' AND rows = 0 AND duration_us = 0 AND error = ''`))
	})

	t.Run("audit_sink checks", func(t *testing.T) {
		all := "{audit,sessions,queries,tool_calls}"
		pgCode(t, sink(f.OrgID, "s", "webhook", "cef", all, nil, nil), "23514")
		pgCode(t, sink(f.OrgID, "s", "FTP", "native", all, nil, nil), "23514") // 00580: any kind name, checked by shape
		pgCode(t, sink(f.OrgID, "s", "webhook", "json", all, nil, nil), "23514")
		pgCode(t, sink(f.OrgID, "s", "webhook", "ocsf", "{}", nil, nil), "23514")
		pgCode(t, sink(f.OrgID, "s", "webhook", "ocsf", "{bogus}", nil, nil), "23514")
		pgCode(t, sink(f.OrgID, "Bad_Name", "webhook", "ocsf", all, nil, nil), "23514")
		pgCode(t, sink(f.OrgID, "s", "webhook", "ocsf", all, []byte{0}, nil), "23514")
		pgCode(t, sink(f.OrgID, "s", "webhook", "ocsf", all, nil, "k"), "23514")
		require.NoError(t, sink(f.OrgID, "s", "syslog", "cef", all, []byte{0}, "k"))
		pgCode(t, sink(f.OrgID, "s", "webhook", "ocsf", "{audit}", nil, nil), "23505")
		require.NoError(t, sink(dbtest.Org(t, pool), "s", "otlp", "native", "{audit}", nil, nil), "names are unique per organization")

		_, err := pool.Exec(ctx, `UPDATE audit_sink SET chain_hash = '\x00' WHERE org_id = $1`, f.OrgID)
		pgCode(t, err, "23514")
		_, err = pool.Exec(ctx, `UPDATE audit_sink SET cursor_xid = NULL WHERE org_id = $1`, f.OrgID)
		pgCode(t, err, "23502")
	})

	t.Run("audit_sink cursors start now", func(t *testing.T) {
		var atSnapshot bool
		var id, qid uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO audit_sink (org_id, name, kind, format, categories)
			VALUES ($1, 'now', 'webhook', 'ocsf', '{audit}')
			RETURNING cursor_xid = pg_snapshot_xmin(pg_current_snapshot()) AND query_cursor_xid = cursor_xid, cursor_id, query_cursor_id`,
			f.OrgID).Scan(&atSnapshot, &id, &qid))
		assert.True(t, atSnapshot, "cursors start at the current snapshot's xmin")
		assert.Equal(t, uuid.Nil, id)
		assert.Equal(t, uuid.Nil, qid)

		// On a quiet cluster xmin equals the inserting xid; the default text tells them apart.
		var def, qdef string
		require.NoError(t, pool.QueryRow(ctx, `SELECT
			max(column_default) FILTER (WHERE column_name = 'cursor_xid'), max(column_default) FILTER (WHERE column_name = 'query_cursor_xid')
			FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'audit_sink'`).Scan(&def, &qdef))
		assert.Equal(t, "pg_snapshot_xmin(pg_current_snapshot())", def)
		assert.Equal(t, "pg_snapshot_xmin(pg_current_snapshot())", qdef)
	})

	t.Run("recording_retention", func(t *testing.T) {
		pgCode(t, retention("1 hour"), "23514")
		require.NoError(t, retention(nil))
		require.NoError(t, retention("1 day"))
		require.NoError(t, retention("30 days"))
	})

	t.Run("references", func(t *testing.T) {
		user := dbtest.User(t, pool, f.OrgID, principal.RoleAdmin)
		_, err := pool.Exec(ctx, `UPDATE audit_sink SET created_by = $1 WHERE org_id = $2 AND name = 's'`, user, f.OrgID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, user)
		require.NoError(t, err)
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM audit_sink WHERE org_id = '`+f.OrgID.String()+`' AND name = 's' AND created_by IS NULL`),
			"the sink stays without its creator")

		other := dbtest.Org(t, pool)
		require.NoError(t, query(other, "query", "SELECT 1"))
		require.NoError(t, sink(other, "gone", "webhook", "ocsf", "{audit}", nil, nil))
		_, err = pool.Exec(ctx, `DELETE FROM organization WHERE id = $1`, other)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM query_event WHERE org_id = '`+other.String()+`'`))
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM audit_sink WHERE org_id = '`+other.String()+`'`))
	})

	t.Run("goose down and up", func(t *testing.T) {
		pr := provider22(t, owner)
		_, err := pr.DownTo(ctx, 400)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_class WHERE relname LIKE 'query_event%' OR relname LIKE 'audit_sink%'`))
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM information_schema.columns WHERE column_name = 'recording_retention'`))
		assert.Equal(t, "p", relkind(t, pool, "audit_event"), "00400 stays")

		_, err = pr.Up(ctx)
		require.NoError(t, err)
		require.NoError(t, query(f.OrgID, "query", "SELECT 1"))
		require.NoError(t, sink(f.OrgID, "s", "webhook", "ocsf", "{audit}", nil, nil))
		require.NoError(t, retention("30 days"))
	})
}
