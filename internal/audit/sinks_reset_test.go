package audit_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestResetSink: from in the past re-reads the events written since; from
// in the future moves the cursor to the current snapshot.
func TestResetSink(t *testing.T) {
	e := newSinkEnv(t)
	r := newReceiver(t)
	now := time.Now()
	old := e.event(t, "member.invite")
	e.backdate(t, old, now.Add(-72*time.Hour))
	recent := e.event(t, "member.remove")
	e.backdate(t, recent, now.Add(-24*time.Hour))
	e.query(t, now.Add(-72*time.Hour))
	qRecent := e.query(t, now.Add(-24*time.Hour))
	var recentXID uint64
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT xid FROM audit_event WHERE id = $1", recent).Scan(&recentXID))
	s, _ := e.create(t, webhook("replay", r.srv.URL), "")

	from := now.Add(-48 * time.Hour).UTC().Truncate(time.Second)
	// An open transaction of a parallel test can hold xmin below the events,
	// and Reset never moves a cursor past xmin: wait until xmin passes them
	// (xmin never decreases, so Reset's own xmin does too).
	require.Eventually(t, func() bool { return e.xmin(t) > max(recentXID, qRecent) }, 20*time.Second, 20*time.Millisecond)
	got, err := e.sinks.Reset(t.Context(), e.admin(), s.ID, from)
	require.NoError(t, err)
	assert.Equal(t, s.ID, got.ID)
	row := e.row(t, s.ID)
	assert.Equal(t, uuid.Nil, row.CursorID)
	assert.Equal(t, uuid.Nil, row.QueryCursorID)
	e.runUntil(t, s.ID, r, recent)
	assert.Equal(t, recentXID, row.CursorXID, "the cursor goes to the first event at or after from")
	assert.Equal(t, qRecent, row.QueryCursorXID, "the query cursor goes to the first query event at or after from")
	assert.False(t, r.delivered(old), "an event written before from stays behind")
	assert.Equal(t, []map[string]any{{"from": from.Format(time.RFC3339)}}, e.audits(t, "audit_sink.reset"))

	before := e.xmin(t)
	_, err = e.sinks.Reset(t.Context(), e.admin(), s.ID, now.Add(time.Hour))
	require.NoError(t, err)
	row = e.row(t, s.ID)
	assert.True(t, before <= row.CursorXID && row.CursorXID <= e.xmin(t), "from in the future: the current snapshot")
	assert.Equal(t, row.CursorXID, row.QueryCursorXID)

	_, err = e.sinks.Reset(t.Context(), e.b.Principal(e.b.AdminID), s.ID, from)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}

// TestResetWaitsRun (Ruling G11): Reset and Update wait for the Run
// delivering the sink; Reset then sets its own cursor, which the Run's
// cursor never overwrites.
func TestResetWaitsRun(t *testing.T) {
	for name, op := range map[string]func(e sinkEnv, s audit.Sink) error{
		"reset": func(e sinkEnv, s audit.Sink) error {
			_, err := e.sinks.Reset(t.Context(), e.admin(), s.ID, time.Now().Add(time.Hour))
			return err
		},
		"update": func(e sinkEnv, s audit.Sink) error {
			_, err := e.sinks.Update(t.Context(), e.admin(), s, "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSinkEnv(t)
			r := newReceiver(t)
			r.hold = make(chan struct{})
			s, _ := e.create(t, webhook("busy", r.srv.URL), "")
			e.event(t, "member.invite")

			run := make(chan error, 1)
			go func() { // until one Run delivered: it held the lock across the delivery
				var err error
				for err == nil && len(r.deliveries()) == 0 {
					err = export.Run(t.Context(), e.deps, e.a.OrgID, s.ID)
					time.Sleep(20 * time.Millisecond)
				}
				run <- err
			}()
			select {
			case <-r.arrived:
			case <-time.After(20 * time.Second):
				t.Fatal("the run never delivered")
			}
			done := make(chan error, 1)
			go func() { done <- op(e, s) }()
			select {
			case err := <-done:
				t.Fatalf("%s did not wait for the run: %v", name, err)
			case <-time.After(300 * time.Millisecond):
			}
			close(r.hold)
			require.NoError(t, <-run)
			require.NoError(t, <-done)
			if name == "reset" {
				assert.Equal(t, uuid.Nil, e.row(t, s.ID).CursorID, "the reset cursor is the last one written")
			}
		})
	}
}
