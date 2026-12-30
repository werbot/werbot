package export

import (
	"encoding/json"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// agentSession starts a session of the fixture's owner on ResourceID for a run of agent "claude".
func agentSession(t *testing.T, sys *pgxpool.Pool, f dbtest.Fixture) (session, run uuid.UUID) {
	t.Helper()
	run = dbtest.AgentRun(t, sys, f.OrgID, dbtest.Agent(t, sys, f.OrgID, f.OwnerID, "claude"), 10, 1)
	session = f.StartSession(t, sys, f.OwnerID)
	_, err := sys.Exec(t.Context(), "UPDATE session SET agent_run_id = $1 WHERE id = $2", run, session)
	require.NoError(t, err)
	return session, run
}

func queryEvent(t *testing.T, sys *pgxpool.Pool, org, session uuid.UUID, kind, text, db string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, sys.QueryRow(t.Context(),
		`INSERT INTO query_event (org_id, session_id, t, kind, text, db, classes, tables, decision, rows, duration_us)
		 VALUES ($1, $2, now() - interval '1 second', $3, $4, $5, '{read}', '{users}', 'allow', 3, 42) RETURNING id`,
		org, session, kind, text, db).Scan(&id))
	return id
}

func TestReadEnrichment(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	plain := f.StartSession(t, pool, f.MemberID)
	agentS, run := agentSession(t, sys, f)
	resource := f.ResourceID.String()

	commitEvent(t, sys, &f.OrgID, auditlog.Event{ActorUserID: &f.MemberID, ActorKind: "user", Action: "session.start",
		TargetType: "resource", TargetID: resource, IP: netip.MustParseAddr("10.0.0.1"), Data: map[string]any{"session_id": plain, "bytes": int64(1) << 60}})
	commitEvent(t, sys, &f.OrgID, auditlog.Event{ActorUserID: &f.OwnerID, ActorKind: "user", Action: "session.deny",
		TargetType: "resource", TargetID: "web", Data: map[string]any{"agent_run_id": run}})
	commitEvent(t, sys, &f.OrgID, auditlog.Event{ActorUserID: &f.OwnerID, ActorKind: "user", Action: "session.start",
		TargetType: "resource", TargetID: resource, Data: map[string]any{"session_id": agentS}})
	commitEvent(t, sys, &f.OrgID, auditlog.Event{ActorUserID: &f.OwnerID, ActorKind: "user", Action: "session.terminate",
		TargetType: "session", TargetID: plain.String()})
	commitEvent(t, sys, &f.OrgID, auditlog.Event{ActorUserID: &f.OwnerID, ActorKind: "user", Action: "member.invite"})

	b := readWant(t, pool, f.OrgID, StreamAudit, 5)
	ns := b.Events

	start := ns[0]
	assert.Equal(t, "sessions", start.Category)
	assert.Equal(t, NativeTarget{Type: "resource", ID: resource, Name: "web", ResourceType: "ssh"}, start.Target)
	assert.Equal(t, &plain, start.SessionID)
	assert.Equal(t, "terminal", start.SessionKind)
	assert.Equal(t, "10.0.0.1", start.IP)
	assert.Equal(t, &f.MemberID, start.Actor.UserID)
	assert.NotEmpty(t, start.Actor.Login)
	assert.NotEmpty(t, start.Actor.Email)
	assert.Empty(t, start.Actor.Agent)
	assert.Equal(t, json.Number("1152921504606846976"), start.Data["bytes"], "data numbers are kept exactly")

	deny := ns[1]
	assert.Equal(t, NativeTarget{Type: "resource", ID: "web", Name: "web", ResourceType: "ssh"}, deny.Target)
	assert.Equal(t, &run, deny.Actor.AgentRunID)
	assert.Equal(t, "claude", deny.Actor.Agent)

	agentStart := ns[2]
	assert.Equal(t, &run, agentStart.Actor.AgentRunID, "the run of the session")
	assert.Equal(t, "claude", agentStart.Actor.Agent)

	terminate := ns[3]
	assert.Equal(t, &plain, terminate.SessionID, "the session target")
	assert.Equal(t, "terminal", terminate.SessionKind)
	assert.Equal(t, NativeTarget{Type: "session", ID: plain.String(), Name: "web", ResourceType: "ssh"}, terminate.Target)

	invite := ns[4]
	assert.Equal(t, "audit", invite.Category)
	assert.Nil(t, invite.SessionID)
	assert.Nil(t, invite.Query)
}

func TestReadQueries(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	session, run := agentSession(t, sys, f)
	q := queryEvent(t, sys, f.OrgID, session, "query", "SELECT 1", "")
	tool := queryEvent(t, sys, f.OrgID, session, "tool_call", "list_tables", "")
	named := queryEvent(t, sys, f.OrgID, session, "query", "SELECT 2", "app")

	b := readWant(t, pool, f.OrgID, StreamQueries, 3)
	require.Equal(t, []uuid.UUID{q, tool, named}, ids(b.Events))
	assert.Equal(t, named, b.NextID)

	n := b.Events[0]
	assert.Equal(t, "queries", n.Category)
	assert.Equal(t, "query.query", n.Action)
	assert.Equal(t, NativeActor{Kind: "user", UserID: &f.OwnerID, Login: n.Actor.Login, Email: n.Actor.Email,
		AgentRunID: &run, Agent: "claude"}, n.Actor)
	assert.NotEmpty(t, n.Actor.Login)
	assert.Equal(t, NativeTarget{Type: "resource", ID: f.ResourceID.String(), Name: "web", ResourceType: "ssh"}, n.Target)
	assert.Equal(t, &session, n.SessionID)
	assert.Equal(t, "terminal", n.SessionKind)
	assert.Equal(t, "10.0.0.1", n.IP)
	require.NotNil(t, n.Query)
	assert.False(t, n.Query.T.IsZero())
	n.Query.T = n.Query.T.UTC()
	assert.Equal(t, NativeQuery{T: n.Query.T, Kind: "query", Text: "SELECT 1", Classes: []string{"read"}, Tables: []string{"users"},
		Decision: "allow", Rows: 3, DurationUS: 42, DBName: "web"}, *n.Query, "db_name falls back to the resource name")

	assert.Equal(t, "tool_calls", b.Events[1].Category)
	assert.Equal(t, "app", b.Events[2].Query.DBName)
}

// TestReadQueriesOrgIsolation (G9): a query event of org A whose session_id
// is a session of org B never gets B's user, resource, session or agent.
func TestReadQueriesOrgIsolation(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	bSession, _ := agentSession(t, sys, b)
	queryEvent(t, sys, b.OrgID, bSession, "query", "SELECT b", "")
	mine := queryEvent(t, sys, a.OrgID, bSession, "query", "SELECT a", "")

	got := readWant(t, pool, a.OrgID, StreamQueries, 1)
	require.Equal(t, []uuid.UUID{mine}, ids(got.Events))
	n := got.Events[0]
	assert.Equal(t, NativeActor{Kind: "gateway"}, n.Actor)
	assert.Equal(t, NativeTarget{Type: "resource"}, n.Target)
	assert.Empty(t, n.SessionKind)
	assert.Empty(t, n.IP)
	assert.Empty(t, n.Query.DBName)
	assert.Equal(t, &bSession, n.SessionID, "the stored id is kept")
}
