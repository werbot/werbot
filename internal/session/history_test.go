package session

import (
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
)

// historySetup is setup with audit_event and query_event partitions from a day back.
func historySetup(t *testing.T) env {
	t.Helper()
	e := setup(t)
	_, err := dbtest.SystemPool(t, e.pool).Exec(bg, `SELECT werbot_month_partitions('audit_event', now() - interval '1 day', now()),
		werbot_month_partitions('query_event', now() - interval '1 day', now())`)
	require.NoError(t, err)
	return e
}

// begin starts p as a session of e (its user, resource, pool and instance unless set).
func (e env) begin(t *testing.T, p Start) uuid.UUID {
	t.Helper()
	p.OrgID, p.GatewayID, p.InstanceID = e.org, e.gw, e.a
	if p.UserID == uuid.Nil {
		p.UserID = e.user
	}
	if p.ResourceID == uuid.Nil {
		p.ResourceID = e.res
	}
	if !p.ClientIP.IsValid() {
		p.ClientIP = netip.MustParseAddr("10.0.0.1")
	}
	id, err := e.svc.Start(bg, p)
	require.NoError(t, err)
	return id
}

// history is the decision history of e's organization of the last hour.
func (e env) history(t *testing.T) []Recorded {
	t.Helper()
	recs, truncated, err := e.svc.DecisionHistory(bg, e.org, time.Now().Add(-time.Hour), time.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	assert.False(t, truncated)
	return recs
}

// agentOf is the agent of run.
func (e env) agentOf(t *testing.T, run uuid.UUID) *uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, e.sys.QueryRow(bg, "SELECT agent_id FROM agent_run WHERE id = $1", run).Scan(&id))
	return &id
}

// bySource returns the records of source by EventID.
func bySource(recs []Recorded, source string) map[string]Recorded {
	out := map[string]Recorded{}
	for _, r := range recs {
		if r.Source == source {
			out[r.EventID] = r
		}
	}
	return out
}

// Allowed sessions: their op, command and classes, the database of their
// session.start row, the agent run with its sponsor as the user; a session
// without a user or a resource is skipped.
func TestHistorySessions(t *testing.T) {
	e := historySetup(t)
	ip := netip.MustParseAddr("10.0.0.7")
	term := e.begin(t, Start{DBName: "app", ClientIP: ip})
	exec := e.begin(t, Start{Kind: "exec", Command: "ls", Classes: []string{"read"}, DBName: "other"})
	bare := e.begin(t, Start{Kind: "exec"})
	run := e.agentRun(t, "a1")
	agent := e.begin(t, Start{Kind: "exec", Command: "uptime", AgentRunID: &run})
	noUser, noResource := e.begin(t, Start{}), e.begin(t, Start{})
	e.exec(t, "UPDATE session SET user_id = NULL WHERE id = $1", noUser)
	e.exec(t, "UPDATE session SET resource_id = NULL WHERE id = $1", noResource)

	got := bySource(e.history(t), SourceSessionStart)
	require.Len(t, got, 4)
	want := func(id uuid.UUID, op, kind, command, db string, classes []string, ip netip.Addr, agentID, runID *uuid.UUID) Recorded {
		return Recorded{Source: SourceSessionStart, EventID: id.String(), At: got[id.String()].At, Allowed: true, UserID: e.user,
			AgentID: agentID, RunID: runID, ResourceID: e.res, Op: op, Kind: kind, Command: command, DBName: db, Classes: classes, IP: ip}
	}
	def := netip.MustParseAddr("10.0.0.1")
	assert.Equal(t, want(term, "connect", "terminal", "", "app", []string{}, ip, nil, nil), got[term.String()])
	assert.Equal(t, want(exec, "exec", "exec", "ls", "other", []string{"read"}, def, nil, nil), got[exec.String()])
	assert.Equal(t, want(bare, "connect", "exec", "", "", []string{}, def, nil, nil), got[bare.String()])
	assert.Equal(t, want(agent, "exec", "exec", "uptime", "", []string{}, def, e.agentOf(t, run), &run), got[agent.String()])
	assert.WithinDuration(t, time.Now(), got[term.String()].At, time.Minute)
}

// TestHistorySessionsPlan: under row-level security too, a session finds its session.start row
// through the time in the index and does not read every audit event of the organization.
func TestHistorySessionsPlan(t *testing.T) {
	e := historySetup(t)
	rec := &sqlOf{}
	_, _ = dbq.New(rec).HistorySessions(bg, dbq.HistorySessionsParams{})
	require.NotEmpty(t, rec.sql)
	require.NoError(t, dbx.InOrgReadOnly(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bg, "SET LOCAL enable_seqscan = off"); err != nil { // the tables are empty
			return err
		}
		plan := genericPlan(t, tx.Conn(), rec.sql)
		scans := strings.Count(plan, " on audit_event_")
		require.Positive(t, scans, plan)
		assert.Len(t, regexp.MustCompile(`Index Cond: .*created_at >= .*created_at <= `).FindAllString(plan, -1), scans, plan)
		return nil
	}))
}

// queryEvent inserts a query event of session at t; it returns its id.
func (e env) queryEvent(t *testing.T, org, session uuid.UUID, kind, decision string, at time.Time) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, e.sys.QueryRow(bg, `INSERT INTO query_event (org_id, session_id, t, kind, text, db, classes, decision)
		VALUES ($1, $2, $3, $4, $4 || ' text', 'app', '{read}', $5) RETURNING id`, org, session, at, kind, decision).Scan(&id))
	return id
}

// Query events of a type with a query action: allowed only on decision
// "allow"; tool calls, file operations, events of a type without a query
// action and of an unknown session are skipped.
func TestHistoryQueries(t *testing.T) {
	e := historySetup(t)
	e.exec(t, "UPDATE resource SET type = 'postgres' WHERE id = $1", e.res)
	sess := e.begin(t, Start{Kind: "stream"})
	run := e.agentRun(t, "a1")
	agentSess := e.begin(t, Start{Kind: "stream", AgentRunID: &run})
	sshSess := e.begin(t, Start{ResourceID: dbtest.Resource(t, e.pool, e.org, "box", nil)})
	at := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	allowed := map[uuid.UUID]bool{
		e.queryEvent(t, e.org, sess, "query", "allow", at):        true,
		e.queryEvent(t, e.org, sess, "execute", "deny", at):       false,
		e.queryEvent(t, e.org, sess, "command", "approval", at):   false,
		e.queryEvent(t, e.org, agentSess, "request", "", at):      false,
		e.queryEvent(t, e.org, agentSess, "request", "allow", at): true,
	}
	e.queryEvent(t, e.org, sess, "tool_call", "allow", at)
	e.queryEvent(t, e.org, sess, "file", "allow", at)
	e.queryEvent(t, e.org, sshSess, "query", "allow", at)
	e.queryEvent(t, e.org, uuid.New(), "query", "allow", at)

	got := bySource(e.history(t), SourceQuery)
	require.Len(t, got, len(allowed))
	for id, allow := range allowed {
		r := got[id.String()]
		assert.Equal(t, allow, r.Allowed, id)
		assert.True(t, at.Equal(r.At), "At is the event's t")
		assert.Equal(t, e.user, r.UserID)
		assert.Equal(t, e.res, r.ResourceID)
		assert.Equal(t, "query", r.Op)
		assert.Equal(t, "stream", r.Kind)
		assert.Equal(t, "app", r.DBName)
		assert.Equal(t, []string{"read"}, r.Classes)
		assert.Equal(t, netip.MustParseAddr("10.0.0.1"), r.IP)
		assert.Contains(t, r.Command, " text")
	}
	var agentRecs int
	for _, r := range got {
		if r.RunID != nil {
			agentRecs++
			assert.Equal(t, run, *r.RunID)
			assert.Equal(t, e.agentOf(t, run), r.AgentID)
		}
	}
	assert.Equal(t, 2, agentRecs, "events of the agent's session name its run")
}

// Each source keeps only records of [from, to), newest first, at most
// perSource; truncated tells that a source had more; an empty window or limit
// is apperr.ErrInvalidArgument.
func TestHistoryWindowAndLimit(t *testing.T) {
	e := historySetup(t)
	from := time.Now().Add(-30 * time.Minute).Truncate(time.Microsecond)
	to := from.Add(20 * time.Minute)
	at := func(id uuid.UUID, ts time.Time) uuid.UUID {
		e.exec(t, "UPDATE session SET started_at = $2 WHERE id = $1", id, ts)
		return id
	}
	at(e.begin(t, Start{}), from.Add(-time.Microsecond))
	at(e.begin(t, Start{}), to)
	first := at(e.begin(t, Start{}), from)
	mid := at(e.begin(t, Start{}), from.Add(5*time.Minute))
	last := at(e.begin(t, Start{}), from.Add(10*time.Minute))
	sess := e.begin(t, Start{})
	e.exec(t, "UPDATE resource SET type = 'postgres' WHERE id = $1", e.res)
	e.exec(t, "UPDATE session SET started_at = $2 WHERE id = $1", sess, to.Add(time.Minute))
	query := e.queryEvent(t, e.org, sess, "query", "allow", from.Add(7*time.Minute))
	e.queryEvent(t, e.org, sess, "query", "allow", from)
	e.exec(t, "UPDATE query_event SET created_at = CASE WHEN id = $1 THEN t ELSE $2 END", query, to)
	user := e.user
	require.NoError(t, e.svc.Deny(bg, e.org, []Denial{{UserID: &user, Resource: "web", Reason: "denied"},
		{UserID: &user, Resource: "web", Reason: "denied"}}))
	e.exec(t, "UPDATE audit_event SET created_at = $1 WHERE action = 'session.deny'", from.Add(-time.Minute))
	e.exec(t, `UPDATE audit_event SET created_at = $1 WHERE id = (SELECT min(id::text)::uuid FROM audit_event
		WHERE action = 'session.deny')`, from.Add(3*time.Minute))

	recs, truncated, err := e.svc.DecisionHistory(bg, e.org, from, to, 3)
	require.NoError(t, err)
	assert.False(t, truncated)
	ids := make([]string, len(recs))
	for i, r := range recs {
		ids[i] = r.EventID
	}
	require.Len(t, ids, 5, "three sessions, one query event and one denial")
	assert.Equal(t, []string{last.String(), query.String(), mid.String()}, []string{ids[0], ids[1], ids[2]}, "newest first")
	assert.Equal(t, SourceSessionDeny, recs[3].Source)
	assert.Equal(t, first.String(), ids[4])

	recs, truncated, err = e.svc.DecisionHistory(bg, e.org, from, to, 2)
	require.NoError(t, err)
	assert.True(t, truncated, "sessions overflow")
	assert.Equal(t, []string{last.String(), query.String(), mid.String()}, []string{recs[0].EventID, recs[1].EventID, recs[2].EventID})
	assert.Len(t, recs, 4)

	_, truncated, err = e.svc.DecisionHistory(bg, e.org, from.Add(-2*time.Minute), from, 1)
	require.NoError(t, err)
	assert.False(t, truncated, "one denial fits")
	e.exec(t, "UPDATE audit_event SET created_at = $1 WHERE action = 'session.deny'", from.Add(-time.Minute))
	recs, truncated, err = e.svc.DecisionHistory(bg, e.org, from.Add(-2*time.Minute), from, 1)
	require.NoError(t, err)
	assert.True(t, truncated, "denials overflow")
	assert.Len(t, recs, 2, "the session before from and one denial")

	for _, bad := range [][2]time.Time{{to, to}, {to, from}} {
		_, _, err = e.svc.DecisionHistory(bg, e.org, bad[0], bad[1], 3)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	}
	_, _, err = e.svc.DecisionHistory(bg, e.org, from, to, 0)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
}

// A source of query events more than perSource long is cut to its newest
// perSource records and marks the history truncated.
func TestHistoryQueriesLimit(t *testing.T) {
	e := historySetup(t)
	e.exec(t, "UPDATE resource SET type = 'postgres' WHERE id = $1", e.res)
	sess := e.begin(t, Start{Kind: "stream"})
	now := time.Now()
	ids := make([]string, 3)
	for i := range ids {
		ids[i] = e.queryEvent(t, e.org, sess, "query", "allow", now.Add(time.Duration(i-3)*time.Minute)).String()
	}
	e.exec(t, "UPDATE query_event SET created_at = t")
	from, to := now.Add(-time.Hour), now.Add(time.Minute)

	queries := func(perSource int) ([]string, bool) {
		recs, truncated, err := e.svc.DecisionHistory(bg, e.org, from, to, perSource)
		require.NoError(t, err)
		var got []string
		for _, r := range recs {
			if r.Source == SourceQuery {
				got = append(got, r.EventID)
			}
		}
		return got, truncated
	}
	got, truncated := queries(3)
	assert.False(t, truncated, "three query events fit")
	assert.Equal(t, []string{ids[2], ids[1], ids[0]}, got)
	got, truncated = queries(2)
	assert.True(t, truncated, "query events overflow")
	assert.Equal(t, []string{ids[2], ids[1]}, got, "the newest perSource")
}
