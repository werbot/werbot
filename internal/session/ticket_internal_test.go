package session_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// agentOf is the principal of a running run of a new agent of userID.
func (e ticketEnv) agentOf(t *testing.T, userID uuid.UUID) principal.Principal {
	t.Helper()
	agent := dbtest.Agent(t, e.pool, e.a.OrgID, userID, "agent-"+uuid.NewString()[:8])
	run := dbtest.AgentRun(t, e.pool, e.a.OrgID, agent, 10, 4)
	p := e.a.Principal(userID)
	p.AgentID, p.RunID = &agent, &run
	return p
}

func (e ticketEnv) internal(t *testing.T, p principal.Principal, in session.InternalTicket) session.StreamTicket {
	t.Helper()
	tk, err := e.svc.CreateInternalTicket(ipCtx(t), p, in, uuid.New())
	require.NoError(t, err)
	return tk
}

// An agent principal with a running run gets an exec ticket for a command
// and a stream ticket for a target, both bound to its run, addressed to an
// online instance serving the resource, valid 30s and not audited.
func TestCreateInternalTicket(t *testing.T) {
	e := newTicketEnv(t)
	p, call := e.agentOf(t, e.a.MemberID), uuid.New()
	audits := e.count(t, "SELECT count(*) FROM audit_event")

	exec := e.internal(t, p, session.InternalTicket{Mode: "exec", Resource: "web", Command: "uname", ToolCallID: &call})
	assert.Equal(t, "exec", exec.Mode)
	assert.Equal(t, "uname", exec.Command)
	assert.Empty(t, exec.Target)
	assert.Equal(t, p.RunID, exec.AgentRunID)
	assert.Equal(t, &call, exec.ToolCallID)
	assert.Equal(t, &e.a.ResourceID, exec.ResourceID)
	assert.Equal(t, []uuid.UUID{e.a.OrgID, e.a.MemberID, e.a.InstanceID}, []uuid.UUID{exec.OrgID, exec.UserID, exec.InstanceID})
	assert.NotEqual(t, uuid.Nil, exec.TargetServerID)
	assert.Equal(t, netip.MustParseAddr("192.0.2.7"), exec.ClientIP)
	assert.Nil(t, exec.UserSessionID)

	stream := e.internal(t, p, session.InternalTicket{Mode: "stream", Resource: "web", Target: "db.internal:5432"})
	assert.Equal(t, "stream", stream.Mode)
	assert.Equal(t, "db.internal:5432", stream.Target)
	assert.Empty(t, stream.Command)
	assert.Nil(t, stream.ToolCallID)
	assert.Equal(t, p.RunID, stream.AgentRunID)

	var ttl float64
	require.NoError(t, e.pool.QueryRow(t.Context(),
		"SELECT extract(epoch FROM expires_at - now())::float8 FROM stream_ticket WHERE id = $1", exec.ID).Scan(&ttl))
	assert.Greater(t, ttl, 29.0)
	assert.LessOrEqual(t, ttl, 31.0)
	assert.Equal(t, audits, e.count(t, "SELECT count(*) FROM audit_event"), "no audit")
	assert.Equal(t, 2, e.tickets(t))
}

// Only an agent principal of a running, unexpired run of its own agent and
// sponsor gets an internal ticket; anything else is ErrPermissionDenied and
// stores no ticket.
func TestCreateInternalTicketRefusesPrincipal(t *testing.T) {
	e := newTicketEnv(t)
	in := session.InternalTicket{Mode: "exec", Resource: "web", Command: "id"}
	live := e.agentOf(t, e.a.MemberID)
	other := e.agentOf(t, e.a.OtherMemberID)

	noRun := live
	noRun.RunID = nil
	noAgent := live
	noAgent.AgentID = nil
	foreignRun := live
	foreignRun.RunID = other.RunID
	foreignSponsor := live
	foreignSponsor.UserID = e.a.OtherMemberID
	foreignOrg := live // org B has a resource "web" on an online instance too
	foreignOrg.OrgID = e.b.OrgID
	e.b.OnlineInstance(t, e.pool, e.b.InstanceID, "ssh")
	cases := map[string]principal.Principal{
		"a person":             e.a.Principal(e.a.MemberID),
		"no run":               noRun,
		"no agent":             noAgent,
		"another agent's run":  foreignRun,
		"another sponsor":      foreignSponsor,
		"another organization": foreignOrg,
		"paused run":           e.withRun(t, e.agentOf(t, e.a.MemberID), "status = 'paused'"),
		"ended run":            e.withRun(t, e.agentOf(t, e.a.MemberID), "status = 'ended', ended_at = now()"),
		"expired run":          e.withRun(t, e.agentOf(t, e.a.MemberID), "expires_at = now() - interval '1 second'"),
	}
	for name, p := range cases {
		_, err := e.svc.CreateInternalTicket(t.Context(), p, in, uuid.New())
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
	}
	assert.Zero(t, e.tickets(t))
}

// withRun updates the run of p with set and returns p.
func (e ticketEnv) withRun(t *testing.T, p principal.Principal, set string) principal.Principal {
	t.Helper()
	_, err := e.pool.Exec(t.Context(), "UPDATE agent_run SET "+set+" WHERE id = $1", *p.RunID)
	require.NoError(t, err)
	return p
}

// A mode other than exec or stream, a command outside 1-65536 bytes, a
// target over 255 bytes, a target on exec or a command on stream is
// ErrInvalidArgument; an unknown resource ErrNotFound; a resource without an
// online instance serving its type ErrUnavailable.
func TestCreateInternalTicketInvalid(t *testing.T) {
	e := newTicketEnv(t)
	p := e.agentOf(t, e.a.MemberID)
	for name, in := range map[string]session.InternalTicket{
		"mode web":          {Mode: "web", Resource: "web", Command: "id"},
		"mode observe":      {Mode: "observe", Resource: "web", Command: "id"},
		"empty command":     {Mode: "exec", Resource: "web"},
		"command too long":  {Mode: "exec", Resource: "web", Command: strings.Repeat("a", 65537)},
		"target on exec":    {Mode: "exec", Resource: "web", Command: "id", Target: "h:1"},
		"command on stream": {Mode: "stream", Resource: "web", Command: "id"},
		"target too long":   {Mode: "stream", Resource: "web", Target: strings.Repeat("h", 256)},
		"NUL in command":    {Mode: "exec", Resource: "web", Command: "id\x00"},
		"bad UTF-8 command": {Mode: "exec", Resource: "web", Command: "id \xff"},
		"NUL in target":     {Mode: "stream", Resource: "web", Target: "h\x00:1"},
		"bad UTF-8 target":  {Mode: "stream", Resource: "web", Target: "h\xc3:1"},
	} {
		_, err := e.svc.CreateInternalTicket(t.Context(), p, in, uuid.New())
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	e.internal(t, p, session.InternalTicket{Mode: "exec", Resource: "web", Command: strings.Repeat("a", 65536)})
	e.internal(t, p, session.InternalTicket{Mode: "stream", Resource: "web", Target: strings.Repeat("h", 255)})

	_, err := e.svc.CreateInternalTicket(t.Context(), p, session.InternalTicket{Mode: "exec", Resource: "missing", Command: "id"}, uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound)

	_, err = e.pool.Exec(t.Context(), "UPDATE gateway_instance SET last_seen_at = now() - interval '46 seconds' WHERE gateway_id = $1", e.a.GatewayID)
	require.NoError(t, err)
	_, err = e.svc.CreateInternalTicket(t.Context(), p, session.InternalTicket{Mode: "exec", Resource: "web", Command: "id"}, uuid.New())
	require.ErrorIs(t, err, apperr.ErrUnavailable, "all instances offline")
	assert.Equal(t, 2, e.tickets(t))
}

// A stream ticket without a target stores NULL: the gateway picks the
// resource's own endpoint.
func TestInternalTicketTargetDefault(t *testing.T) {
	e := newTicketEnv(t)
	tk := e.internal(t, e.agentOf(t, e.a.MemberID), session.InternalTicket{Mode: "stream", Resource: "web"})
	assert.Empty(t, tk.Target)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM stream_ticket WHERE id = $1 AND target IS NULL AND command IS NULL", tk.ID))
}

// Lookup and Consume return the command, target, run and tool call of an
// internal ticket; a terminal ticket has none of them.
func TestLookupInternalTicket(t *testing.T) {
	e := newTicketEnv(t)
	p, call := e.agentOf(t, e.a.MemberID), uuid.New()
	exec := e.internal(t, p, session.InternalTicket{Mode: "exec", Resource: "web", Command: "uptime", ToolCallID: &call})
	stream := e.internal(t, p, session.InternalTicket{Mode: "stream", Resource: "web", Target: "h:22", ToolCallID: &call})

	got, err := e.svc.LookupStreamTicket(t.Context(), e.a.OrgID, e.a.InstanceID, exec.ID)
	require.NoError(t, err)
	assert.Equal(t, "uptime", got.Command)
	assert.Empty(t, got.Target)
	assert.Equal(t, p.RunID, got.AgentRunID)
	assert.Equal(t, &call, got.ToolCallID)
	assert.Equal(t, "web", got.ResourceName)

	got, err = e.svc.LookupStreamTicket(t.Context(), e.a.OrgID, e.a.InstanceID, stream.ID)
	require.NoError(t, err)
	assert.Equal(t, "h:22", got.Target)
	assert.Empty(t, got.Command)
	assert.Equal(t, p.RunID, got.AgentRunID)

	spent, err := e.svc.ConsumeStreamTicket(t.Context(), exec.ID)
	require.NoError(t, err)
	assert.Equal(t, []any{"exec", "uptime", p.RunID, &call}, []any{spent.Mode, spent.Command, spent.AgentRunID, spent.ToolCallID})

	term, err := e.svc.LookupStreamTicket(t.Context(), e.a.OrgID, e.a.InstanceID, e.terminal(t, e.a.MemberID).ID)
	require.NoError(t, err)
	assert.Empty(t, term.Command)
	assert.Empty(t, term.Target)
	assert.Nil(t, term.AgentRunID)
	assert.Nil(t, term.ToolCallID)
}
