package session

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// recording inserts the recording of session id in format.
func (e env) recording(t *testing.T, id uuid.UUID, format string) {
	t.Helper()
	e.exec(t, "INSERT INTO recording (session_id, org_id, store, format) VALUES ($1, $2, 'fs', $3)", id, e.org, format)
}

// Info reads a session of its organization only: an agent session names its
// run and the sponsor as user; EventsComplete waits for the querylog to be
// finished and for its querylog.ingest jobs; a session without a querylog is
// complete.
func TestSessionInfo(t *testing.T) {
	e := setup(t)
	run := e.agentRun(t, "a1")
	id, err := e.startAgent(&run, nil, nil)
	require.NoError(t, err)

	info, err := e.svc.Info(bg, e.org, id)
	require.NoError(t, err)
	require.NotNil(t, info.AgentRunID)
	assert.Equal(t, run, *info.AgentRunID)
	assert.Equal(t, e.user, info.UserID, "the sponsor")
	assert.Equal(t, [3]string{"exec", "ls", "web"}, [3]string{info.Kind, info.Command, info.ResourceName})
	assert.Nil(t, info.EndedAt)
	assert.Empty(t, info.ResourceLabels)
	assert.True(t, info.EventsComplete, "no querylog")

	complete := func() bool {
		t.Helper()
		info, err := e.svc.Info(bg, e.org, id)
		require.NoError(t, err)
		return info.EventsComplete
	}
	e.recording(t, id, "querylog")
	assert.False(t, complete(), "querylog not finished")

	client, err := river.NewClient(riverpgxv5.New(e.pool), &river.Config{})
	require.NoError(t, err)
	job, err := client.Insert(bg, QuerylogIngestArgs{Org: e.org, SessionID: id, Chunk: 0}, nil)
	require.NoError(t, err)
	e.exec(t, "UPDATE recording SET final_hash = decode(repeat('11', 32), 'hex') WHERE session_id = $1", id)
	assert.False(t, complete(), "finished with an available querylog.ingest job")

	e.exec(t, "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE id = $1", job.Job.ID)
	assert.True(t, complete(), "finished and ingested")

	terminal := e.open(t, &e.a, 0)
	e.recording(t, terminal, "asciicast")
	info, err = e.svc.Info(bg, e.org, terminal)
	require.NoError(t, err)
	assert.True(t, info.EventsComplete, "an asciicast without a command")
	assert.Equal(t, [2]string{"terminal", ""}, [2]string{info.Kind, info.Command})
	assert.Nil(t, info.AgentRunID)

	other := dbtest.Org(t, e.pool)
	_, err = e.svc.Info(bg, other, id)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another organization")
	_, err = e.svc.Info(bg, e.org, uuid.Must(uuid.NewV7()))
	require.ErrorIs(t, err, apperr.ErrNotFound)
}

// sessionQuery inserts a query event of session id run at.
func (e env) sessionQuery(t *testing.T, org, id uuid.UUID, at time.Time, kind, text, decision, errText string, classes, tables []string, rows int64) {
	t.Helper()
	if classes == nil {
		classes = []string{}
	}
	if tables == nil {
		tables = []string{}
	}
	e.exec(t, `INSERT INTO query_event (org_id, session_id, t, kind, text, classes, tables, decision, rows, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, org, id, at, kind, text, classes, tables, decision, rows, errText)
}

// auditOf inserts an audit event of org with action on target and data, now.
func (e env) auditOf(t *testing.T, org uuid.UUID, action, targetType, targetID, data string) {
	t.Helper()
	e.exec(t, `INSERT INTO audit_event (org_id, actor_kind, action, target_type, target_id, data)
		VALUES ($1, 'system', $2, $3, $4, $5::jsonb)`, org, action, targetType, targetID, data)
}

// startedAt is the start of session id.
func (e env) startedAt(t *testing.T, id uuid.UUID) (at time.Time) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, "SELECT started_at FROM session WHERE id = $1", id).Scan(&at))
	return at
}

// Events merges the command, the query events and the audit events that
// target the session by time with their fields; with more than limit events
// it keeps the first ⌈limit/2⌉ and the last ⌊limit/2⌋, with the total.
func TestSessionEvents(t *testing.T) {
	e := setup(t)
	id := e.startExec(t, e.res, "psql -c 'select 1'", []string{"read"})
	started := e.startedAt(t, id)
	e.auditOf(t, e.org, "session.terminate", "session", id.String(), `{"reason": "admin ended it"}`)
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	e.sessionQuery(t, e.org, id, at.Add(1*time.Second), "query", "SELECT 1", "", "", []string{"read"}, []string{"t1"}, 1)
	e.sessionQuery(t, e.org, id, at.Add(2*time.Second), "query", "DROP TABLE t1", "deny", "denied by policy", []string{"destructive"}, []string{"t1"}, 0)
	e.sessionQuery(t, e.org, id, at.Add(3*time.Second), "tool_call", "ssh_exec", "", "", nil, nil, 0)

	events, total, err := e.svc.Events(bg, e.org, id, 5000)
	require.NoError(t, err)
	assert.Equal(t, 5, total)
	require.Len(t, events, 5)
	assert.Equal(t, sdk.SessionEvent{At: started.UTC(), Kind: "command", Text: "psql -c 'select 1'", Classes: []string{"read"}}, eventUTC(events[0]))
	assert.Equal(t, [3]string{"session.terminate", "admin ended it", ""}, [3]string{events[1].Kind, events[1].Text, events[1].Decision})
	assert.Equal(t, sdk.SessionEvent{At: at.Add(time.Second), Kind: "query", Text: "SELECT 1",
		Classes: []string{"read"}, Tables: []string{"t1"}, Rows: 1}, eventUTC(events[2]))
	assert.Equal(t, sdk.SessionEvent{At: at.Add(2 * time.Second), Kind: "query", Text: "DROP TABLE t1", Decision: "deny",
		Error: "denied by policy", Classes: []string{"destructive"}, Tables: []string{"t1"}}, eventUTC(events[3]))
	assert.Equal(t, [2]string{"tool_call", "ssh_exec"}, [2]string{events[4].Kind, events[4].Text})

	for i := 4; i <= 8; i++ {
		e.sessionQuery(t, e.org, id, at.Add(time.Duration(i)*time.Second), "query", "q", "", "", nil, nil, 0)
	}
	events, total, err = e.svc.Events(bg, e.org, id, 4)
	require.NoError(t, err)
	assert.Equal(t, 10, total)
	require.Len(t, events, 4)
	assert.Equal(t, [2]string{"command", "session.terminate"}, [2]string{events[0].Kind, events[1].Kind}, "the first two")
	assert.Equal(t, []time.Time{at.Add(7 * time.Second), at.Add(8 * time.Second)},
		[]time.Time{events[2].At.UTC(), events[3].At.UTC()}, "the last two")

	events, total, err = e.svc.Events(bg, e.org, id, 1)
	require.NoError(t, err)
	assert.Equal(t, 10, total)
	require.Len(t, events, 1)
	assert.Equal(t, "command", events[0].Kind, "⌈1/2⌉ first, ⌊1/2⌋ last")
}

// eventUTC returns ev with At in UTC, for comparison.
func eventUTC(ev sdk.SessionEvent) sdk.SessionEvent { ev.At = ev.At.UTC(); return ev }

// Audit events that target the session become events: a refused command
// with its command, classes and decision deny, any other action with its
// reason. Audit events of the session's start and end (they target the
// resource) and another organization's events never appear.
func TestSessionEventsAudit(t *testing.T) {
	e := setup(t)
	id := e.open(t, &e.a, 0)
	sid := id.String()
	e.auditOf(t, e.org, "session.command_denied", "session", sid,
		`{"command": "rm -r /srv", "classes": ["destructive", "write"], "reason": "command_rule", "paths": ["/srv"]}`)
	e.auditOf(t, e.org, "session.observe", "session", sid, `{"session_id": "`+sid+`"}`)
	e.auditOf(t, e.org, "session.end", "resource", e.res.String(), `{"session_id": "`+sid+`", "reason": "closed"}`)
	other := dbtest.Org(t, e.pool)
	e.auditOf(t, other, "session.terminate", "session", sid, `{"reason": "foreign"}`)
	e.sessionQuery(t, other, id, time.Now(), "query", "foreign", "", "", nil, nil, 0)

	events, total, err := e.svc.Events(bg, e.org, id, 10)
	require.NoError(t, err)
	assert.Equal(t, 2, total, "only the organization's events that target the session")
	require.Len(t, events, 2)
	assert.Equal(t, sdk.SessionEvent{At: events[0].At, Kind: "session.command_denied", Text: "rm -r /srv", Decision: "deny",
		Classes: []string{"destructive", "write"}}, events[0])
	assert.Equal(t, [3]string{"session.observe", "", ""}, [3]string{events[1].Kind, events[1].Text, events[1].Decision})

	_, _, err = e.svc.Events(bg, other, id, 10)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another organization")
	_, _, err = e.svc.Events(bg, e.org, uuid.Must(uuid.NewV7()), 10)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	for _, limit := range []int{0, -1, 5001} {
		_, _, err = e.svc.Events(bg, e.org, id, limit)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, "limit %d", limit)
	}
}
