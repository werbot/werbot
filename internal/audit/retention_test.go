package audit_test

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// Old test data lives in 2020: Run with the real now and 720h drops it and
// keeps the current partitions, where export.gap events are written.
var (
	jan10 = time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC)
	jan20 = time.Date(2020, 1, 20, 0, 0, 0, 0, time.UTC)
)

// retEnv runs retention on pool (werbot_app); its SQL runs on sys
// (werbot_system) and its schema changes on owner (werbot_owner).
type retEnv struct{ pool, sys, owner *pgxpool.Pool }

func newRetEnv(t *testing.T) retEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	e := retEnv{pool: pool, sys: dbtest.SystemPool(t, pool), owner: dbtest.OwnerPool(t, pool)}
	for _, parent := range []string{"audit_event", "query_event"} {
		e.exec(t, "SELECT werbot_month_partitions($1, '2020-01-15+00', '2020-02-15+00')", parent)
	}
	return e
}

func (e retEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

func (e retEnv) auditAt(t *testing.T, org uuid.UUID, action string, at time.Time) {
	t.Helper()
	e.exec(t, "INSERT INTO audit_event (org_id, actor_kind, action, created_at) VALUES ($1, 'system', $2, $3)", org, action, at)
}

func (e retEnv) queryAt(t *testing.T, org uuid.UUID, kind string, at time.Time) {
	t.Helper()
	e.exec(t, "INSERT INTO query_event (org_id, session_id, t, kind, created_at) VALUES ($1, uuidv7(), $3, $2, $3)", org, kind, at)
}

// sink inserts a sink whose cursors start at the current snapshot: events
// written before it count as delivered, events written after it do not.
func (e retEnv) sink(t *testing.T, org uuid.UUID, name string, enabled bool, categories ...string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"INSERT INTO audit_sink (org_id, name, kind, format, categories, enabled) VALUES ($1, $2, 'webhook', 'native', $3, $4) RETURNING id",
		org, name, categories, enabled).Scan(&id))
	return id
}

// deliverAll moves both cursors of sink id past every committed event.
func (e retEnv) deliverAll(t *testing.T, id uuid.UUID) {
	t.Helper()
	e.exec(t, "UPDATE audit_sink SET cursor_xid = pg_current_xact_id(), query_cursor_xid = pg_current_xact_id() WHERE id = $1", id)
}

func (e retEnv) exists(t *testing.T, table string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT to_regclass($1) IS NOT NULL", table).Scan(&ok))
	return ok
}

func (e retEnv) run(t *testing.T, retention time.Duration, now time.Time) error {
	t.Helper()
	return audit.NewRetention(e.pool, retention, nil, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Run(t.Context(), now)
}

type gapData struct {
	SinkID uuid.UUID `json:"sink_id"`
	Stream string    `json:"stream"`
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Count  int64     `json:"count"`
}

// gaps returns the export.gap events of org by target sink and stream.
func (e retEnv) gaps(t *testing.T, org uuid.UUID) map[string]gapData {
	t.Helper()
	rows, err := e.sys.Query(t.Context(),
		`SELECT actor_kind, target_type, target_id, data FROM audit_event WHERE org_id = $1 AND action = 'export.gap'`, org)
	require.NoError(t, err)
	out := map[string]gapData{}
	for rows.Next() {
		var kind, targetType, targetID string
		var raw []byte
		require.NoError(t, rows.Scan(&kind, &targetType, &targetID, &raw))
		var g gapData
		require.NoError(t, json.Unmarshal(raw, &g))
		assert.Equal(t, "system", kind)
		assert.Equal(t, "audit_sink", targetType)
		assert.Equal(t, g.SinkID.String(), targetID)
		out[targetID+"/"+g.Stream] = g
	}
	require.NoError(t, rows.Err())
	return out
}

func key(id uuid.UUID, stream string) string { return id.String() + "/" + stream }

// TestRetentionDropsOldPartitions: only months that ended at least the
// retention ago go; retention 0 keeps everything.
func TestRetentionDropsOldPartitions(t *testing.T) {
	e := newRetEnv(t)
	for _, parent := range []string{"audit_event", "query_event"} {
		e.exec(t, "SELECT werbot_month_partitions($1, '2030-01-15+00', '2030-06-15+00')", parent)
	}
	e.auditAt(t, dbtest.Org(t, e.pool), "member.invite", time.Date(2030, 4, 30, 0, 0, 0, 0, time.UTC))
	now := time.Date(2030, 6, 15, 0, 0, 0, 0, time.UTC)

	require.NoError(t, e.run(t, 0, now.AddDate(10, 0, 0)))
	assert.True(t, e.exists(t, "audit_event_202001"), "retention 0 keeps everything")

	// April 2030 ends on 2030-05-01: it goes once now - retention reaches that instant.
	boundary := time.Date(2030, 5, 1, 0, 0, 0, 0, time.UTC).Add(720 * time.Hour)
	require.NoError(t, e.run(t, 720*time.Hour, boundary.Add(-time.Nanosecond)))
	assert.True(t, e.exists(t, "audit_event_203004"), "one instant before the end + retention")
	require.NoError(t, e.run(t, 720*time.Hour, boundary))
	assert.False(t, e.exists(t, "audit_event_203004"), "end == now - retention")
	assert.True(t, e.exists(t, "audit_event_203005"))

	require.NoError(t, e.run(t, 720*time.Hour, now))
	for _, parent := range []string{"audit_event", "query_event"} {
		for _, m := range []string{"202001", "202002", "203001", "203004"} {
			assert.False(t, e.exists(t, parent+"_"+m), parent+"_"+m)
		}
		for _, m := range []string{"203005", "203006"} {
			assert.True(t, e.exists(t, parent+"_"+m), parent+"_"+m)
		}
	}
	require.NoError(t, e.run(t, 720*time.Hour, now), "a second pass finds nothing to drop")
}

// TestRetentionWritesGap: each sink gets one export.gap per stream with the
// undelivered events of its categories, in its own organization.
func TestRetentionWritesGap(t *testing.T) {
	e := newRetEnv(t)
	a, b := dbtest.Org(t, e.pool), dbtest.Org(t, e.pool)
	all := e.sink(t, a, "all", true, "audit", "sessions")
	queries := e.sink(t, a, "queries", true, "queries")
	other := e.sink(t, b, "other", true, "audit", "queries", "tool_calls")
	e.auditAt(t, a, "member.invite", jan10)
	e.auditAt(t, a, "member.remove", jan10.Add(time.Hour))
	e.auditAt(t, a, "session.start", jan20)
	e.queryAt(t, a, "query", jan10)
	e.queryAt(t, a, "tool_call", jan20)
	e.auditAt(t, b, "member.invite", jan20)
	late := e.sink(t, a, "late", true, "audit", "sessions", "queries", "tool_calls")
	e.deliverAll(t, late) // nothing lost

	require.NoError(t, e.run(t, 720*time.Hour, time.Now()))
	assert.False(t, e.exists(t, "audit_event_202001"))
	assert.False(t, e.exists(t, "query_event_202001"))

	gotA := e.gaps(t, a)
	assert.Equal(t, map[string]gapData{
		key(all, "audit"):       {SinkID: all, Stream: "audit", From: jan10, To: jan20, Count: 3},
		key(queries, "queries"): {SinkID: queries, Stream: "queries", From: jan10, To: jan10, Count: 1},
	}, gotA, "queries is not told of tool_call, all of no query; late lost nothing")
	assert.NotContains(t, gotA, key(late, "audit"))
	assert.Equal(t, map[string]gapData{
		key(other, "audit"): {SinkID: other, Stream: "audit", From: jan20, To: jan20, Count: 1},
	}, e.gaps(t, b))
}

// TestRetentionGapDisabledSink: a disabled sink is told of what it lost too.
func TestRetentionGapDisabledSink(t *testing.T) {
	e := newRetEnv(t)
	a := dbtest.Org(t, e.pool)
	off := e.sink(t, a, "off", false, "audit")
	e.auditAt(t, a, "member.invite", jan10)
	require.NoError(t, e.run(t, 720*time.Hour, time.Now()))
	assert.Equal(t, int64(1), e.gaps(t, a)[key(off, "audit")].Count)
}
