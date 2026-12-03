package export

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunDeliversInOrder(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	_, err := e.pool.Exec(t.Context(), `INSERT INTO audit_event (org_id, actor_kind, action)
		SELECT $1, 'system', 'member.invite' FROM generate_series(1, 1200)`, e.org)
	require.NoError(t, err)
	var want []uuid.UUID
	rows, err := e.pool.Query(t.Context(), "SELECT id FROM audit_event WHERE org_id = $1 ORDER BY xid, id", e.org)
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		want = append(want, id)
	}
	require.NoError(t, rows.Err())

	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(h.all()) >= 1200 }))
	assert.Equal(t, []int{500, 500, 200}, lens(h.got()))
	assert.Equal(t, want, h.all(), "(xid, id) order, each event once")
	s := e.state(t, sink)
	assert.Equal(t, want[len(want)-1], s.CursorID)
	assert.NotNil(t, s.Success)
	assert.Nil(t, s.LastError)
}

func TestRunFailureKeepsCursor(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	h.status.Store(http.StatusInternalServerError)
	sink := e.webhookSink(t, h, "ocsf")
	before := e.state(t, sink)
	e2 := e.events(t, acts("member.invite", "member.remove")...)[1]

	err := e.runUntil(t, sink, func(err error) bool { return err != nil })
	require.EqualError(t, err, "webhook: status 500")
	s := e.state(t, sink)
	assert.Equal(t, before.CursorXID, s.CursorXID, "cursor kept")
	assert.Equal(t, before.CursorID, s.CursorID, "cursor kept")
	assert.Nil(t, s.Chain, "chain kept")
	assert.Nil(t, s.ChainEvent, "chain kept")
	require.NotNil(t, s.LastError)
	assert.Equal(t, "webhook: status 500", *s.LastError)
	require.NotNil(t, s.FailingSince)
	_, err = e.pool.Exec(t.Context(), "UPDATE audit_sink SET alerted_at = now() WHERE id = $1", sink)
	require.NoError(t, err)
	require.Error(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Equal(t, *s.FailingSince, *e.state(t, sink).FailingSince, "one failing episode keeps its start")

	_, bodies, _ := h.take()
	h.status.Store(http.StatusOK)
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	_, again, _ := h.take()
	assert.Equal(t, bodies[:2], again, "the same events with the same chain")
	s = e.state(t, sink)
	assert.Equal(t, e2, s.CursorID)
	assert.Equal(t, e2, *s.ChainEvent)
	assert.Len(t, s.Chain, 32)
	assert.Nil(t, s.LastError)
	assert.Nil(t, s.FailingSince)
	assert.Nil(t, s.AlertedAt)
	assert.NotNil(t, s.Success)
}

func TestRunGoneDisables(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	h.status.Store(http.StatusGone)
	sink := e.webhookSink(t, h, "native")
	e.exec(t, "UPDATE audit_sink SET failing_since = now() - interval '2 hours', alerted_at = now() WHERE id = $1", sink)
	before := e.state(t, sink)
	e.event(t, "member.invite")

	require.NoError(t, e.runUntil(t, sink, func(error) bool { return !e.state(t, sink).Enabled }))
	s := e.state(t, sink)
	assert.Nil(t, s.FailingSince, "a re-enabled sink starts a new episode")
	assert.Nil(t, s.AlertedAt)
	require.NotNil(t, s.LastError)
	assert.Equal(t, "gone (410)", *s.LastError)
	assert.Equal(t, before.CursorID, s.CursorID, "cursor kept")
	var kind, data string
	require.NoError(t, e.pool.QueryRow(t.Context(), `SELECT actor_kind, data::text FROM audit_event
		WHERE org_id = $1 AND action = 'audit_sink.disabled' AND target_type = 'audit_sink' AND target_id = $2`,
		e.org, sink.String()).Scan(&kind, &data))
	assert.Equal(t, "system", kind)
	assert.JSONEq(t, `{"status": 410}`, data)

	n := len(h.got())
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Len(t, h.got(), n, "a disabled sink delivers nothing")
}
