package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// restStand is the real services and bob, a member of a who has what a disabling ends:
// sign-ins, a grant, a request, an agent run and a session. b is another organization.
type restStand struct {
	stage4
	a   dbtest.Tenant
	bob uuid.UUID
}

func newRestStand(t *testing.T) restStand {
	t.Helper()
	s := restStand{stage4: newStage4(t, slog.New(slog.DiscardHandler))}
	s.a = dbtest.NewFullTenant(t, s.pool, "a")
	dbtest.NewFullTenant(t, s.pool, "b")
	s.bob = s.a.Member
	return s
}

func (s restStand) inA(t *testing.T, fn func(ctx context.Context, tx pgx.Tx) error) {
	t.Helper()
	require.NoError(t, dbx.InOrg(t.Context(), s.pool, s.a.ID, uuid.Nil, func(tx pgx.Tx) error { return fn(t.Context(), tx) }))
}

func (s restStand) deprovision(t *testing.T) {
	t.Helper()
	s.inA(t, func(ctx context.Context, tx pgx.Tx) error {
		return s.d.Identity.Deprovision(ctx, tx, s.a.ID, s.bob, identity.ReasonSCIM, "scim:test")
	})
}

// state is every row of every table with an organization, and every job.
func (s restStand) state(t *testing.T) (out map[string]string) {
	t.Helper()
	rows, err := s.sys.Query(t.Context(), `SELECT c.relname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition AND a.attname = 'org_id' ORDER BY 1`)
	require.NoError(t, err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Greater(t, len(tables), 30)
	out = map[string]string{}
	for _, table := range append(tables, "river_job") {
		var all string
		require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT coalesce(string_agg(to_jsonb(t)::text, E'\n' ORDER BY to_jsonb(t)::text), '') FROM "+
			pgx.Identifier{table}.Sanitize()+" t").Scan(&all), table)
		out[table] = all
	}
	return out
}

// notified runs fn and counts the notifications of the servers that it causes.
func (s restStand) notified(t *testing.T, fn func()) (n int) {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), s.pool.Config().ConnConfig)
	require.NoError(t, err)
	defer conn.Close(context.Background()) //nolint:errcheck // the end of the test
	for _, channel := range []string{pgnotify.OrgChanged, pgnotify.SessionTerminate, "the_end"} {
		_, err := conn.Exec(t.Context(), "LISTEN "+channel)
		require.NoError(t, err)
	}
	fn()
	_, err = s.sys.Exec(t.Context(), "NOTIFY the_end")
	require.NoError(t, err)
	for {
		got, err := conn.WaitForNotification(t.Context())
		require.NoError(t, err)
		if got.Channel == "the_end" {
			return n
		}
		n++
	}
}

// TestDeprovisionTwice: a directory repeats its order for a member who is disabled already.
// Nothing happens: no row of any table changes, there is no event and no job, and no server
// is told anything.
func TestDeprovisionTwice(t *testing.T) {
	s := newRestStand(t)
	before := s.state(t)
	require.Positive(t, s.notified(t, func() { s.deprovision(t) }), "control")
	after := s.state(t)
	for _, table := range []string{"membership", "user_session", "cli_session", "access_grant", "approval", "agent_run", "audit_event"} {
		require.NotEqual(t, before[table], after[table], "control: %s", table)
	}
	require.Zero(t, s.notified(t, func() { s.deprovision(t) }))
	assert.Equal(t, after, s.state(t))
}

// TestRemovalEndsSessions: a removal asks the gateway to end every open session of bob and of
// his agent, more than fit into the queue of its stream, with an event for each. The sessions
// of the owner and of organization B go on, and there is nothing to end a second time.
func TestRemovalEndsSessions(t *testing.T) {
	s := newRestStand(t)
	const more = tunnel.ControlQueueSize
	_, err := s.sys.Exec(t.Context(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, kind)
		SELECT $1, $2, $3, $4, $5, '10.0.0.1', 'terminal' FROM generate_series(1, $6)`, s.a.ID, s.bob, s.a.Resource, s.a.Pool, s.a.Instance, more)
	require.NoError(t, err)
	_, err = s.sys.Exec(t.Context(), `INSERT INTO session (org_id, user_id, agent_run_id, resource_id, gateway_id, gateway_instance_id, client_ip, kind)
		VALUES ($1, NULL, $2, $4, $5, $6, '10.0.0.1', 'exec'), ($1, $3, NULL, $4, $5, $6, '10.0.0.1', 'terminal')`,
		s.a.ID, s.a.AgentRun, s.a.Owner, s.a.Resource, s.a.Pool, s.a.Instance)
	require.NoError(t, err)
	const ends = "SELECT count(*) FROM session WHERE terminate_requested_at IS NOT NULL AND terminate_reason = 'removed'"
	require.Zero(t, countRows(t, s.sys, ends), "control")
	sessions := countRows(t, s.sys, "SELECT count(*) FROM session")

	owner := principal.With(t.Context(), principal.Principal{UserID: s.a.Owner, OrgID: s.a.ID, Role: principal.RoleOwner})
	told := s.notified(t, func() { require.NoError(t, s.d.Identity.RemoveMember(owner, s.bob)) })
	assert.Greater(t, told, more+2)
	assert.Equal(t, more+2, countRows(t, s.sys, ends))
	assert.Equal(t, sessions, countRows(t, s.sys, "SELECT count(*) FROM session"))
	assert.Equal(t, 1, countRows(t, s.sys, "SELECT count(*) FROM session WHERE org_id = $1 AND terminate_requested_at IS NULL", s.a.ID), "the owner")
	assert.Equal(t, more+2, countRows(t, s.sys, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'session.terminate' AND data->>'reason' = 'removed'", s.a.ID))
	pending, err := s.d.Sessions.PendingTerminations(t.Context(), s.a.ID, s.a.Instance)
	require.NoError(t, err)
	assert.Len(t, pending, more+2)
}

// TestTicketOfClosedMember: bob opened a web terminal and his agent a command, and their
// tickets have not reached the gateway yet. Once his access is closed they open nothing,
// though they are still there; the ticket of the owner does.
func TestTicketOfClosedMember(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	f.OnlineInstance(t, pool, f.InstanceID, "ssh")
	s := stage4Of(t, pool, slog.New(slog.DiscardHandler))
	users := tunnelUsers{ids: s.d.Identity, agents: s.d.Agents, sessions: s.d.Sessions}
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4)
	byAgent := f.Principal(f.MemberID)
	byAgent.AgentID, byAgent.RunID = &agent, &run
	ctx := t.Context()
	tickets := map[string]session.StreamTicket{}
	var err error
	tickets["agent"], err = s.d.Sessions.CreateInternalTicket(ctx, byAgent, session.InternalTicket{Mode: "exec", Resource: "web", Command: "uname"}, uuid.New())
	require.NoError(t, err)
	for name, p := range map[string]principal.Principal{"member": f.Principal(f.MemberID), "owner": f.Principal(f.OwnerID)} {
		tickets[name], err = s.d.Sessions.CreateTerminalTicket(ctx, p, "web", 80, 24, uuid.New())
		require.NoError(t, err)
	}
	open := func() (names []string) {
		for _, name := range []string{"agent", "member", "owner"} {
			_, _, err := users.ByWebTicket(ctx, f.OrgID, tickets[name].InstanceID, tickets[name].ID)
			if err == nil {
				names = append(names, name)
			} else {
				require.ErrorIs(t, err, apperr.ErrPermissionDenied)
			}
		}
		return names
	}
	require.Equal(t, []string{"agent", "member", "owner"}, open(), "control")
	require.NoError(t, dbx.InOrg(ctx, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return s.d.Identity.CloseAccess(ctx, tx, f.OrgID, f.MemberID, identity.ReasonSCIM, "scim:test")
	}))
	assert.Equal(t, []string{"owner"}, open())
	assert.Equal(t, 3, countRows(t, s.sys, "SELECT count(*) FROM stream_ticket WHERE org_id = $1", f.OrgID))
}
