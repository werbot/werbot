package export

import (
	"errors"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestRunQueriesFailingAlerts: while the queries stream of a sink fails, the
// audit stream's deliveries keep the failing episode: failing_since stays,
// last_success_at does not move, and the schedule alerts once.
func TestRunQueriesFailingAlerts(t *testing.T) {
	e, client := scheduleEnv(t)
	emails := &fakeEmails{}
	e.deps.Emails = emails
	owner := dbtest.User(t, e.pool, e.org, "owner")
	h := newHook(t)
	h.reject.Store("queries")
	sink := e.webhookSink(t, h, "native", "audit", "queries")
	a1 := e.event(t, "member.invite")
	writeQueryCommitted(t, e)

	err := e.runUntil(t, sink, func(err error) bool { return err != nil && e.state(t, sink).CursorID == a1 })
	require.EqualError(t, err, "webhook: status 500")
	// Runs before the events were visible were healthy; age the episode.
	e.exec(t, `UPDATE audit_sink SET failing_since = now() - interval '61 minutes',
		last_success_at = now() - interval '2 hours' WHERE id = $1`, sink)
	aged := e.state(t, sink)

	a2 := e.event(t, "member.remove")
	require.Error(t, e.runUntil(t, sink, func(err error) bool { return err != nil && e.state(t, sink).CursorID == a2 }),
		"audit events delivered, queries still failing")
	require.Error(t, Run(t.Context(), e.deps, e.org, sink), "no audit events, queries still failing")
	s := e.state(t, sink)
	assert.Equal(t, *aged.FailingSince, *s.FailingSince, "the episode keeps its start")
	assert.Equal(t, *aged.Success, *s.Success, "audit deliveries are not a healthy run")

	require.NoError(t, schedule(t.Context(), e.deps, client))
	got := emails.take()
	require.Len(t, got, 1)
	assert.Equal(t, e.email(t, owner), got[0].to)
	assert.Equal(t, "audit_sink_failing", got[0].template)
	rec := httptest.NewRecorder()
	e.deps.Metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	m := regexp.MustCompile(`werbot_audit_sink_lag_seconds\{sink="` + sink.String() + `"\} (\d+)`).FindStringSubmatch(rec.Body.String())
	require.NotNil(t, m)
	lag, _ := strconv.Atoi(m[1])
	assert.GreaterOrEqual(t, lag, 7200, "lag counts from the last healthy run")
	require.NoError(t, schedule(t.Context(), e.deps, client))
	assert.Empty(t, emails.take(), "one email per episode")

	h.reject.Store("")
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	s = e.state(t, sink)
	assert.Nil(t, s.FailingSince)
	assert.Nil(t, s.AlertedAt)
	assert.Nil(t, s.LastError)
	assert.True(t, s.Success.After(*aged.Success))
}

// TestRunFormatErrorStops: an event its format refuses stops the sink: the
// error is recorded, nothing is delivered, cursor and chain stay; no event
// is skipped.
func TestRunFormatErrorStops(t *testing.T) {
	e := newRunEnv(t)
	e.deps.Formats["ocsf"] = func(ev Native, c *Chain) (Record, error) {
		if ev.Action == "member.remove" {
			return Record{}, errors.New("cannot format member.remove")
		}
		return chainFormat(ev, c)
	}
	h := newHook(t)
	sink := e.webhookSink(t, h, "ocsf")
	before := e.state(t, sink)
	e.events(t, acts("member.invite", "member.remove", "member.invite")...)

	err := e.runUntil(t, sink, func(err error) bool { return err != nil })
	require.EqualError(t, err, "cannot format member.remove")
	s := e.state(t, sink)
	assert.Equal(t, before.CursorXID, s.CursorXID)
	assert.Equal(t, before.CursorID, s.CursorID)
	assert.Nil(t, s.Chain)
	require.NotNil(t, s.LastError)
	assert.Equal(t, "cannot format member.remove", *s.LastError)
	assert.NotNil(t, s.FailingSince)
	assert.Empty(t, h.all(), "nothing passes the refused event")
}

// TestRunPanicRecorded: a panic while exporting rolls the batch back and
// is recorded on the sink with a fixed text, so the sink still alerts.
func TestRunPanicRecorded(t *testing.T) {
	e := newRunEnv(t)
	e.deps.Formats["native"] = func(Native, *Chain) (Record, error) { panic("format bug") }
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	before := e.state(t, sink)
	commitEvent(t, e.pool, &e.org, auditlog.Event{Action: "member.invite"})

	err := e.runUntil(t, sink, func(err error) bool { return err != nil })
	require.EqualError(t, err, "export: internal error")
	s := e.state(t, sink)
	assert.Equal(t, before.CursorID, s.CursorID)
	require.NotNil(t, s.LastError)
	assert.Equal(t, "export: internal error", *s.LastError)
	assert.NotNil(t, s.FailingSince)
	assert.Contains(t, e.logs.String(), "format bug", "the panic is logged for the operator")
}

// TestRecordFailureSkipsDisabled: a failure recorded after the sink was
// disabled leaves it as it is: no error and no failing episode to alert on.
func TestRecordFailureSkipsDisabled(t *testing.T) {
	e := newRunEnv(t)
	sink := e.webhookSink(t, newHook(t), "native")
	e.exec(t, "UPDATE audit_sink SET enabled = false WHERE id = $1", sink)

	recordFailure(t.Context(), e.deps, e.org, sink, errors.New("boom"))
	s := e.state(t, sink)
	assert.Nil(t, s.LastError)
	assert.Nil(t, s.FailingSince)
}
