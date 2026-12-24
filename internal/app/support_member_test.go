package app

import (
	"context"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// supportServices are the real services with staff as a temporary admin of f.
type supportServices struct {
	stage4
	f              dbtest.Fixture
	staff, request uuid.UUID
}

func newSupportServices(t *testing.T) supportServices {
	t.Helper()
	s := supportServices{stage4: newStage4(t, slog.New(slog.DiscardHandler))}
	s.f = dbtest.Seed(t, s.pool)
	s.f.OnlineInstance(t, s.pool, s.f.InstanceID, "ssh")
	s.staff, s.request = dbtest.NewSupport(t, s.pool, dbtest.Tenant{ID: s.f.OrgID, Name: "Customer"})
	s.grant(t)
	return s
}

func (s supportServices) grant(t *testing.T) {
	t.Helper()
	s.exec(t, "UPDATE support_access_request SET status = 'active', started_at = now(), expires_at = now() + interval '1 hour' WHERE id = $1", s.request)
	require.NoError(t, s.system(func(tx pgx.Tx) error {
		return s.d.Identity.AddSupportMember(t.Context(), tx, s.f.OrgID, s.staff, "admin", time.Now().Add(time.Hour), s.request)
	}))
}

func (s supportServices) system(fn func(pgx.Tx) error) error {
	return dbx.System(context.Background(), s.pool, dbx.ReasonSupport, fn)
}

func (s supportServices) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := s.sys.Exec(context.Background(), query, args...)
	require.NoError(t, err)
}

func (s supportServices) expire(t *testing.T) {
	t.Helper()
	s.exec(t, "UPDATE membership SET expires_at = now() - interval '1 second' WHERE user_id = $1", s.staff)
}

// TestExpiredSupportMCPAndTickets: the remote MCP endpoint runs nothing for support,
// during the access and after it, neither in the live run nor in a new one, and once the
// access has expired the ticket of a web terminal lets nobody in.
func TestExpiredSupportMCPAndTickets(t *testing.T) {
	s := newSupportServices(t)
	ctx := t.Context()
	mcpSession := func(user uuid.UUID, name string) uuid.UUID {
		return s.f.MCPSession(t, s.pool, user, dbtest.Agent(t, s.pool, s.f.OrgID, user, name))
	}
	live, fresh := mcpSession(s.staff, "live"), mcpSession(s.staff, "fresh")
	s.exec(t, `INSERT INTO agent_run (org_id, agent_id, sponsor_user_id, client, status, max_actions, max_concurrent, expires_at, cli_session_id)
		SELECT org_id, agent_id, user_id, 'claude-code', 'running', 10, 1, now() + interval '1 hour', id FROM cli_session WHERE id = $1`, live)
	runs := mcpRuns{s.d.Agents, s.d.Identity}
	info, err := runs.RunForSession(ctx, s.f.OrgID, mcpSession(s.f.AdminID, "admin"), "claude-code")
	require.NoError(t, err)
	require.Equal(t, "admin", info.Role)
	refused := func(name string, id uuid.UUID, want error) {
		t.Helper()
		_, err := runs.RunForSession(ctx, s.f.OrgID, id, "claude-code")
		assert.ErrorIs(t, err, want, name)
	}
	refused("live run", live, apperr.ErrPermissionDenied)
	refused("new run", fresh, apperr.ErrPermissionDenied)
	users := tunnelUsers{ids: s.d.Identity, agents: s.d.Agents, sessions: s.d.Sessions}
	ticket, err := s.d.Sessions.CreateTerminalTicket(ctx, s.f.Principal(s.staff), "web", 80, 24, uuid.New())
	require.NoError(t, err)
	u, _, err := users.ByWebTicket(ctx, s.f.OrgID, ticket.InstanceID, ticket.ID)
	require.NoError(t, err)
	require.Equal(t, s.staff, u.ID)

	s.expire(t)
	refused("live run, expired", live, apperr.ErrNotFound)
	refused("new run, expired", fresh, apperr.ErrPermissionDenied)
	_, _, err = users.ByWebTicket(ctx, s.f.OrgID, ticket.InstanceID, ticket.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}

// TestSupportAgentStartTellsAccessLeft: the gateway learns the end of the access also for
// a session of an agent of support.
func TestSupportAgentStartTellsAccessLeft(t *testing.T) {
	s := newSupportServices(t)
	s.exec(t, "INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by) VALUES ($1, 'user', $2, $3, $2)",
		s.f.OrgID, s.staff, s.f.ResourceID)
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.staff, "a1"), 10, 4)
	var left time.Duration
	_, err := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Sessions.Start(t.Context(), tunnel.SessionStart{
		OrgID: s.f.OrgID, UserID: s.staff, ResourceID: s.f.ResourceID, GatewayID: s.f.GatewayID, InstanceID: s.f.InstanceID,
		ClientIP: netip.MustParseAddr("203.0.113.7"), Kind: "exec", Command: "uname", AgentRunID: &run, AccessLeft: &left})
	require.NoError(t, err)
	assert.InDelta(t, time.Hour, left, float64(time.Minute))
}

// TestSupportEndEndsGatewaySessions: the end asks the gateways to end the sessions of
// staff and of their agents, with its reason, and no session of others. A connection
// that signed in during the access opens nothing in a later one; one that signs in
// then does.
func TestSupportEndEndsGatewaySessions(t *testing.T) {
	s := newSupportServices(t)
	ctx := t.Context()
	now := func() time.Time {
		at, err := s.d.Sessions.Now(ctx)
		require.NoError(t, err)
		return at
	}
	start := func(user uuid.UUID, at time.Time) (uuid.UUID, error) {
		return s.d.Sessions.Start(ctx, session.Start{OrgID: s.f.OrgID, UserID: user, ResourceID: s.f.ResourceID, GatewayID: s.f.GatewayID,
			InstanceID: s.f.InstanceID, ClientIP: netip.MustParseAddr("203.0.113.7"), Kind: "terminal", AuthAt: at})
	}
	signedIn := now()
	mine, err := start(s.staff, signedIn)
	require.NoError(t, err)
	other, err := start(s.f.MemberID, now())
	require.NoError(t, err)
	reason := func(id uuid.UUID) (reason string) {
		require.NoError(t, s.sys.QueryRow(ctx, "SELECT coalesce(terminate_reason, '') FROM session WHERE id = $1", id).Scan(&reason))
		return reason
	}

	require.NoError(t, s.system(func(tx pgx.Tx) error {
		if err := s.d.Identity.RemoveSupportMember(ctx, tx, s.f.OrgID, s.staff, s.request); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE support_access_request SET status = 'ended' WHERE id = $1", s.request)
		return err
	}))
	assert.Equal(t, []string{"support_access", ""}, []string{reason(mine), reason(other)})
	_, err = start(s.staff, signedIn)
	require.ErrorIs(t, err, apperr.ErrNotFound)

	require.NoError(t, s.sys.QueryRow(ctx, `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
		SELECT org_id, requested_by, requester_name, requester_email, reason, role, duration, now() + interval '12 hours'
		FROM support_access_request WHERE id = $1 RETURNING id`, s.request).Scan(&s.request))
	s.grant(t)
	_, err = start(s.staff, signedIn)
	require.ErrorIs(t, err, session.ErrSessionsRevoked)
	_, err = start(s.staff, now())
	require.NoError(t, err)
}
