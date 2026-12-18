package export

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestRunReverseCommitOrder: A takes its xid first, B commits e2, then A
// writes e1 and stays open. Run delivers nothing while A is open, then e1
// before e2: (xid, id) order, nothing skipped.
func TestRunReverseCommitOrder(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	ctx := t.Context()
	a, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = a.Rollback(ctx) }()
	_, err = a.Exec(ctx, "SELECT pg_current_xact_id()")
	require.NoError(t, err)
	e2 := e.event(t, "member.remove")
	e1, _ := writeEvent(t, a, &e.org, auditlog.Event{Action: "member.invite"})

	require.NoError(t, Run(ctx, e.deps, e.org, sink))
	assert.Empty(t, h.all(), "nothing passes an open transaction")
	require.NoError(t, a.Commit(ctx))
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(h.all()) >= 2 }))
	assert.Equal(t, []uuid.UUID{e1, e2}, h.all())
}

// TestRunSingleExecutor: a second Run of a sink that is delivering returns
// at once without delivering; every event arrives once.
func TestRunSingleExecutor(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	h.hold = make(chan struct{})
	sink := e.webhookSink(t, h, "native")
	want := e.events(t, acts("member.invite", "member.remove")...)

	done := make(chan error, 1)
	go func() {
		for len(h.all()) == 0 {
			if err := Run(t.Context(), e.deps, e.org, sink); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case <-h.arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("no delivery")
	}
	var withXID int
	require.NoError(t, dbtest.LoginPool(t, e.pool).QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND backend_xid IS NOT NULL`).Scan(&withXID))
	assert.Zero(t, withXID, "a Run waiting on its receiver holds no xid (Ruling G11)")
	start := time.Now()
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Less(t, time.Since(start), time.Second, "the second Run does not wait")
	assert.Len(t, h.got(), 1, "the second Run delivers nothing")
	close(h.hold)
	require.NoError(t, <-done)
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Equal(t, want, h.all(), "each event once")
}

// TestRunCrashRedelivers: a failure after Deliver, before COMMIT, rolls the
// cursor back; the next Run delivers the same events with the same chain.
func TestRunCrashRedelivers(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	sink := e.webhookSink(t, h, "ocsf")
	owner := dbtest.OwnerPool(t, e.pool)
	_, err := owner.Exec(t.Context(), `
		CREATE FUNCTION crash() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'crash'; END $$;
		CREATE TRIGGER crash BEFORE UPDATE OF cursor_id ON audit_sink FOR EACH ROW WHEN (OLD.cursor_id IS DISTINCT FROM NEW.cursor_id) EXECUTE FUNCTION crash()`)
	require.NoError(t, err)
	e.events(t, acts("member.invite", "member.remove")...)

	err = e.runUntil(t, sink, func(err error) bool { return err != nil })
	require.ErrorContains(t, err, "crash")
	_, first, _ := h.take()
	require.Len(t, first, 2)
	s := e.state(t, sink)
	assert.Nil(t, s.Chain, "the chain rolled back")
	require.NotNil(t, s.LastError, "a database failure is recorded, so the sink still alerts")
	assert.Equal(t, "export: database error (SQLSTATE P0001)", *s.LastError)
	assert.NotNil(t, s.FailingSince)
	_, err = owner.Exec(t.Context(), "DROP TRIGGER crash ON audit_sink")
	require.NoError(t, err)

	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	_, again, _ := h.take()
	assert.Equal(t, first, again, "the same ids with the same chain hashes")
	checkChain(t, again, e.state(t, sink).Chain)
}

// TestRunCategoriesFilter: events outside the categories are passed by the
// cursor, never delivered; the queries stream is not read without its
// categories.
func TestRunCategoriesFilter(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	sessions := e.webhookSink(t, h, "native", "sessions")
	queries := e.webhookSink(t, newHook(t), "native", "queries")
	e.event(t, "member.invite")
	s1 := e.event(t, "session.start")
	e.event(t, "member.remove")
	s2 := e.event(t, "session.end")
	last := e.event(t, "member.invite")

	require.NoError(t, e.runUntil(t, sessions, func(error) bool { return e.state(t, sessions).CursorID == last }))
	assert.Equal(t, []uuid.UUID{s1, s2}, h.all())

	q := writeQueryCommitted(t, e)
	require.NoError(t, e.runUntil(t, queries, func(error) bool { return e.state(t, queries).QueryCursorID == q }))
	require.NoError(t, Run(t.Context(), e.deps, e.org, sessions))
	assert.Equal(t, uuid.Nil, e.state(t, sessions).QueryCursorID, "the queries stream is not read")
}

// TestRunDeliversOwnGap: a sink gets the export.gap addressed to it whatever
// its categories, and never another sink's gap or other audit events
// (Ruling F-I1).
func TestRunDeliversOwnGap(t *testing.T) {
	e := newRunEnv(t)
	h, ha := newHook(t), newHook(t)
	queries := e.webhookSink(t, h, "native", "queries")
	audit := e.webhookSink(t, ha, "native", "audit")
	gap := func(sink uuid.UUID) auditlog.Event {
		return auditlog.Event{Action: "export.gap", TargetType: "audit_sink", TargetID: sink.String()}
	}
	ids := e.events(t, gap(queries), auditlog.Event{Action: "member.invite"}, gap(audit))

	require.NoError(t, e.runUntil(t, queries, func(error) bool { return e.state(t, queries).CursorID == ids[2] }))
	assert.Equal(t, ids[:1], h.all(), "its own gap only")
	require.NoError(t, e.runUntil(t, audit, func(error) bool { return e.state(t, audit).CursorID == ids[2] }))
	assert.Equal(t, ids[1:], ha.all(), "another sink's gap is not delivered")
}

func writeQueryCommitted(t *testing.T, e *runEnv) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		id, _ = writeQuery(t, tx, e.org)
		return nil
	}))
	return id
}

// TestRunCutsAtMaxBytes: a batch stops before the event that would pass
// maxBatchBytes; one larger event goes alone; the cursor never skips one.
func TestRunCutsAtMaxBytes(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	sink := e.webhookSink(t, h, "ocsf")
	pad := auditlog.Event{Action: "member.invite", Data: map[string]any{"pad": strings.Repeat("x", 300<<10)}}
	want := e.events(t, pad, pad, pad, pad, pad, pad,
		auditlog.Event{Action: "member.invite", Data: map[string]any{"pad": strings.Repeat("y", 2<<20)}},
		auditlog.Event{Action: "member.remove"})

	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(h.all()) >= len(want) }))
	batches, bodies, _ := h.take()
	assert.Equal(t, []int{3, 3, 1, 1}, lens(batches))
	assert.Equal(t, want, slices.Concat(batches...))
	checkChain(t, bodies, e.state(t, sink).Chain)
}

// TestRunOtherOrgArgs: job args naming another organization reach no sink:
// neither this org's events nor the other org's go to it.
func TestRunOtherOrgArgs(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	e.event(t, "member.invite")
	readWant(t, e.pool, e.org, StreamAudit, 1)

	other := uuid.New()
	_, err := e.pool.Exec(t.Context(), "INSERT INTO organization (id, name) VALUES ($1, 'other')", other)
	require.NoError(t, err)
	commitEvent(t, e.pool, &other, auditlog.Event{Action: "member.invite"})
	readWant(t, e.pool, other, StreamAudit, 1)
	require.NoError(t, Run(t.Context(), e.deps, other, sink))
	assert.Empty(t, h.all())
	assert.Nil(t, e.state(t, sink).Success, "no update")
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Len(t, h.all(), 1)
}

// TestResetWaitDoesNotHoldExport: Reset's LockSink is its first statement,
// so while it waits for sink A it holds no xid and sink B's Run delivers an
// event committed after the wait began.
func TestResetWaitDoesNotHoldExport(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	a := e.webhookSink(t, newHook(t), "native")
	b := e.webhookSink(t, h, "native")
	ctx := t.Context()
	holder, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(ctx) }()
	require.NoError(t, dbq.New(holder).LockSink(ctx, a))
	waiting := make(chan error, 1)
	go func() {
		waiting <- dbx.InOrg(ctx, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error { return dbq.New(tx).LockSink(ctx, a) })
	}()
	require.Eventually(t, func() bool {
		var n int
		_ = e.pool.QueryRow(ctx, "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted").Scan(&n)
		return n > 0
	}, 5*time.Second, 10*time.Millisecond, "the reset waits")

	ev := e.event(t, "member.invite")
	require.NoError(t, e.runUntil(t, b, func(error) bool { return len(h.all()) > 0 }))
	assert.Equal(t, []uuid.UUID{ev}, h.all())
	require.NoError(t, holder.Rollback(ctx))
	require.NoError(t, <-waiting)
}
