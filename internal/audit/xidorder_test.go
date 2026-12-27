package audit_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// moved is how much further the counter of the former cluster is in these tests.
const moved = 1_000_000_000

// moveEnv is an installation with the sink s of org a, which takes both streams.
type moveEnv struct {
	sinkEnv
	r *receiver
	s audit.Sink
}

func newMoveEnv(t *testing.T) moveEnv {
	t.Helper()
	e := moveEnv{sinkEnv: newSinkEnv(t), r: newReceiver(t)}
	in := webhook("moved", e.r.srv.URL)
	in.Categories = []string{"audit", "queries"}
	e.s, _ = e.create(t, in, "")
	return e
}

// change is exec for any number of rows.
func (e sinkEnv) change(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// pair writes an audit event and a query event of org a.
func (e sinkEnv) pair(t *testing.T) (ids [2]uuid.UUID) {
	t.Helper()
	ids[0] = e.event(t, "member.invite")
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"INSERT INTO query_event (org_id, session_id, t, kind) VALUES ($1, uuidv7(), now(), 'query') RETURNING id", e.a.OrgID).Scan(&ids[1]))
	return ids
}

// raise makes the numbers of the events with the ids, none: of all, those of a cluster that
// is further by moved.
func (e sinkEnv) raise(t *testing.T, ids ...uuid.UUID) {
	t.Helper()
	for _, table := range []string{"audit_event", "query_event"} {
		e.change(t, "UPDATE "+table+" SET xid = (xid::text::bigint + $1)::text::xid8 WHERE $2::uuid[] IS NULL OR id = ANY($2)", moved, ids)
	}
}

func (e sinkEnv) raiseCursors(t *testing.T) {
	t.Helper()
	e.change(t, `UPDATE audit_sink SET cursor_xid = (cursor_xid::text::bigint + $1)::text::xid8,
		query_cursor_xid = (query_cursor_xid::text::bigint + $1)::text::xid8`, moved)
}

func (e sinkEnv) keepOrder(t *testing.T, cluster string) (offset int64) {
	t.Helper()
	require.NoError(t, audit.KeepOrder(t.Context(), e.pool, cluster))
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT xid_offset FROM installation").Scan(&offset))
	return offset
}

// got are the pairs of want that the sink received, in this order and as often.
func (e moveEnv) got(want ...[2]uuid.UUID) (ids [2][]uuid.UUID) {
	stream := map[uuid.UUID]int{}
	for _, p := range want {
		stream[p[0]], stream[p[1]] = 0, 1
	}
	for _, d := range e.r.deliveries() {
		for _, ev := range d.events {
			if i, ok := stream[ev.ID]; ok {
				ids[i] = append(ids[i], ev.ID)
			}
		}
	}
	return ids
}

// deliver runs the sink until it has both events of p.
func (e moveEnv) deliver(t *testing.T, p [2]uuid.UUID) {
	t.Helper()
	e.runUntil(t, e.s.ID, e.r, p[0])
	e.runUntil(t, e.s.ID, e.r, p[1])
}

// each is want as the two streams have it.
func each(want ...[2]uuid.UUID) (ids [2][]uuid.UUID) {
	for _, p := range want {
		ids[0], ids[1] = append(ids[0], p[0]), append(ids[1], p[1])
	}
	return ids
}

// TestKeepOrderAfterMove: the export of a database from a cluster with a higher counter goes
// on, whether the cursor or only undelivered events are above the counter of this one: old
// events first, each once. The same after another move.
func TestKeepOrderAfterMove(t *testing.T) {
	for name, tc := range map[string]struct{ cursorAbove, undelivered bool }{
		"cursor above":                         {cursorAbove: true},
		"cursor above, undelivered events":     {cursorAbove: true, undelivered: true},
		"cursor below, undelivered ones above": {undelivered: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newMoveEnv(t)
			want := [][2]uuid.UUID{e.pair(t)}
			e.deliver(t, want[0])
			var offset int64
			for _, cluster := range []string{"second", "third"} {
				if tc.undelivered {
					want = append(want, e.pair(t))
				}
				if tc.cursorAbove {
					e.raise(t)
					e.raiseCursors(t)
				} else {
					last := want[len(want)-1]
					e.raise(t, last[0], last[1])
				}
				next := e.keepOrder(t, cluster)
				assert.Greater(t, next, offset+moved/2, cluster)
				offset = next
				want = append(want, e.pair(t))
				e.deliver(t, want[len(want)-1])
				assert.Equal(t, each(want...), e.got(want...), "%s: old ones first, each once", cluster)
			}
			assert.Equal(t, offset, e.keepOrder(t, "third"), "the next start changes nothing")
			assert.Equal(t, offset, e.keepOrder(t, ""), "also when it cannot read the number of the cluster")
			assert.Equal(t, offset, e.keepOrder(t, "fourth"), "also on a cluster that goes on with the same counter")
			s, _ := e.create(t, webhook("later", e.r.srv.URL), "")
			row := e.row(t, s.ID)
			assert.Greater(t, min(row.CursorXID, row.QueryCursorXID), uint64(offset), "a new sink does not begin with the old events")
		})
	}
}

// TestKeepOrderInPlace: a database whose numbers are right keeps them, and its columns the
// defaults of the migrations.
func TestKeepOrderInPlace(t *testing.T) {
	t.Parallel()
	e := newMoveEnv(t)
	defaults := func() (d []string) {
		rows, err := e.sys.Query(t.Context(), `SELECT pg_get_expr(d.adbin, d.adrelid) FROM pg_attrdef d JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
			WHERE a.atttypid = 'xid8'::regtype AND d.adrelid IN ('audit_event'::regclass, 'query_event'::regclass, 'audit_sink'::regclass) ORDER BY d.adrelid, d.adnum`)
		require.NoError(t, err)
		d, err = pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return d
	}
	before := defaults()
	require.Len(t, before, 4)
	want := [][2]uuid.UUID{e.pair(t), e.pair(t)}
	assert.Zero(t, e.keepOrder(t, ""))
	assert.Zero(t, e.keepOrder(t, "first"))
	assert.Zero(t, e.keepOrder(t, "first"))
	assert.Equal(t, before, defaults())
	var cluster string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT xid_cluster FROM installation").Scan(&cluster))
	assert.Equal(t, "first", cluster)
	e.deliver(t, want[1])
	assert.Equal(t, each(want...), e.got(want...))
}

// TestKeepOrderEarlyEvents: events that were written on the new cluster before KeepOrder go
// out too, each once, and a sink that was created there does not begin with the old ones.
func TestKeepOrderEarlyEvents(t *testing.T) {
	t.Parallel()
	e := newMoveEnv(t)
	old, waiting := e.pair(t), e.pair(t)
	e.deliver(t, waiting)
	e.change(t, "UPDATE audit_sink SET created_at = created_at - interval '1 hour'")
	left := e.pair(t)
	e.raise(t)
	e.raiseCursors(t)
	early := e.pair(t)
	other := e
	other.r = newReceiver(t)
	in := webhook("early", other.r.srv.URL)
	in.Categories = e.s.Categories
	other.s, _ = e.create(t, in, "")
	second := e.pair(t)
	require.NotZero(t, e.keepOrder(t, "second"))
	after := e.pair(t)
	for _, m := range []moveEnv{e, other} {
		m.deliver(t, after)
	}
	all := [][2]uuid.UUID{old, waiting, left, early, second, after}
	assert.Equal(t, each(all...), e.got(all...))
	assert.Equal(t, each(early, second, after), other.got(all...))
}

// TestKeepOrderSameCluster: a start on the known cluster looks at the organizations with a
// sink, so a counter that went back is found; the others are searched on another cluster.
func TestKeepOrderSameCluster(t *testing.T) {
	t.Parallel()
	for name, cursors := range map[string]bool{"cursor above": true, "only events above": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newMoveEnv(t)
			require.Zero(t, e.keepOrder(t, "same"))
			first := e.pair(t)
			if cursors {
				e.deliver(t, first)
				e.raiseCursors(t)
			}
			e.raise(t)
			e.change(t, "INSERT INTO audit_event (org_id, actor_kind, action, xid) VALUES ($1, 'system', 'member.invite', $2::bigint::text::xid8)", e.b.OrgID, 3*moved)
			assert.Greater(t, e.keepOrder(t, "same"), int64(2*moved), "also above the events of an organization without a sink")
			next := e.pair(t)
			e.deliver(t, next)
			assert.Equal(t, each(first, next), e.got(first, next))
		})
	}
	t.Run("no sink", func(t *testing.T) {
		t.Parallel()
		e := newSinkEnv(t)
		require.Zero(t, e.keepOrder(t, "same"))
		e.pair(t)
		e.raise(t)
		assert.Zero(t, e.keepOrder(t, "same"), "nothing exports them")
		assert.Greater(t, e.keepOrder(t, "other"), int64(moved/2))
	})
}

// TestExportAheadOfCounter: a run that finds its cursor above the counter fails, and the
// sink does not look fresh. After the next start it goes on.
func TestExportAheadOfCounter(t *testing.T) {
	t.Parallel()
	e := newMoveEnv(t)
	first := e.pair(t)
	e.deliver(t, first)
	before := e.sink(t)
	require.NotNil(t, before.LastSuccessAt)
	e.raise(t)
	e.raiseCursors(t)
	next := e.pair(t)
	for range 2 {
		require.NoError(t, export.Run(t.Context(), e.deps, e.a.OrgID, e.s.ID), "the schedule asks again, without a growing wait")
	}
	assert.Equal(t, 1, strings.Count(e.logs.String(), `level=WARN msg="audit export stopped: the database was replaced under the server: restart the server"`), "once for the operator")
	assert.NotContains(t, e.logs.String(), e.r.srv.URL)
	failed := e.sink(t)
	assert.Equal(t, "the database was replaced under the server: restart the server", failed.LastError)
	assert.NotNil(t, failed.FailingSince)
	assert.Equal(t, before.LastSuccessAt, failed.LastSuccessAt)

	require.NotZero(t, e.keepOrder(t, "second"))
	e.deliver(t, next)
	assert.Equal(t, each(first, next), e.got(first, next))
	assert.Empty(t, e.sink(t).LastError)
}

// TestSinkLagWaitingEvent: the page shows the age of the first event that waits for the sink.
func TestSinkLagWaitingEvent(t *testing.T) {
	t.Parallel()
	e := newMoveEnv(t)
	first := e.pair(t)
	e.deliver(t, first)
	assert.Less(t, e.sink(t).LagSeconds, int64(60))
	for table, age := range map[string]int64{"query_event": 300, "audit_event": 600} {
		e.change(t, "SELECT werbot_month_partitions($1, now() - interval '1 hour', now())", table)
		p := e.pair(t)
		e.change(t, "UPDATE "+table+" SET created_at = now() - make_interval(secs => $1) WHERE id = ANY($2)", age, p[:])
		assert.GreaterOrEqual(t, e.sink(t).LagSeconds, age, table)
		e.deliver(t, p)
		assert.Less(t, e.sink(t).LagSeconds, int64(60), table)
	}
}

func (e moveEnv) sink(t *testing.T) audit.Sink {
	t.Helper()
	all, err := e.sinks.List(t.Context(), e.admin())
	require.NoError(t, err)
	require.Len(t, all, 1)
	return all[0]
}

func (e sinkEnv) xmax(t *testing.T) (x uint64) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT pg_snapshot_xmax(pg_current_snapshot())").Scan(&x))
	return x
}

// TestResetAfterMove: Reset goes by the numbers after the move, in both directions.
func TestResetAfterMove(t *testing.T) {
	t.Parallel()
	e := newMoveEnv(t)
	old := e.pair(t)
	for _, table := range []string{"audit_event", "query_event"} {
		e.change(t, "UPDATE "+table+" SET created_at = greatest(created_at - interval '2 hours', date_trunc('month', created_at))")
	}
	e.raise(t)
	e.raiseCursors(t)
	require.NotZero(t, e.keepOrder(t, "second"))
	passed := e.pair(t)
	written := e.xmax(t) // Reset never goes past a transaction that a parallel test has open
	require.Eventually(t, func() bool { return e.xmin(t) >= written }, 20*time.Second, 20*time.Millisecond)
	_, err := e.sinks.Reset(t.Context(), e.admin(), e.s.ID, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.Greater(t, e.row(t, e.s.ID).CursorXID, uint64(moved/2))
	next := e.pair(t)
	e.deliver(t, next)
	assert.Empty(t, e.got(old, passed)[0], "the reset passed both")
	_, err = e.sinks.Reset(t.Context(), e.admin(), e.s.ID, time.Now().Add(-time.Minute))
	require.NoError(t, err)
	e.deliver(t, passed)
	assert.Equal(t, each(passed), e.got(old, passed), "the reset goes to the first event after its time")
}

// TestKeepOrderBesideWriter: a transaction that is open while the numbers change keeps its
// events: those it wrote before and those it writes after.
func TestKeepOrderBesideWriter(t *testing.T) {
	t.Parallel()
	e := newMoveEnv(t)
	first := e.pair(t)
	e.deliver(t, first)
	e.raise(t)
	e.raiseCursors(t)
	insert := "INSERT INTO audit_event (org_id, actor_kind, action) VALUES ($1, 'system', 'member.invite') RETURNING id"
	var ids [2]uuid.UUID
	begun, err := e.sys.Begin(t.Context()) // has a number and writes only later
	require.NoError(t, err)
	defer begun.Rollback(t.Context()) //nolint:errcheck // a no-op after Commit
	_, err = begun.Exec(t.Context(), "SELECT pg_current_xact_id()")
	require.NoError(t, err)
	wrote, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer wrote.Rollback(t.Context()) //nolint:errcheck // a no-op after Commit
	require.NoError(t, wrote.QueryRow(t.Context(), insert, e.a.OrgID).Scan(&ids[0]))
	done := make(chan error, 1)
	go func() { done <- audit.KeepOrder(t.Context(), e.pool, "second") }()
	login := dbtest.LoginPool(t, e.pool)
	require.Eventually(t, func() bool {
		var n int
		err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n)
		return err == nil && n == 1
	}, 20*time.Second, 10*time.Millisecond, "it waits for the writer")
	require.NoError(t, wrote.Commit(t.Context()))
	require.NoError(t, <-done)
	require.NoError(t, begun.QueryRow(t.Context(), insert, e.a.OrgID).Scan(&ids[1]))
	require.NoError(t, begun.Commit(t.Context()))
	e.runUntil(t, e.s.ID, e.r, ids[0])
	e.runUntil(t, e.s.ID, e.r, ids[1])
}
