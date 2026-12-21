package session_test

import (
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// newRelayEnv is a ticketEnv whose instances of a.GatewayID and b.GatewayID
// are online and accept relayed SSH streams.
func newRelayEnv(t *testing.T) ticketEnv {
	t.Helper()
	e := newTicketEnv(t)
	e.a.OnlineInstance(t, e.pool, e.a.InstanceID, "ssh", session.RelayCapability)
	e.b.OnlineInstance(t, e.pool, e.b.InstanceID, "ssh", session.RelayCapability)
	return e
}

func (e ticketEnv) sql(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// refusal is the one error CheckRelayPool and CreateRelayTicket give p for
// the pool; it is apperr.ErrNotFound and leaves no new ticket.
func (e ticketEnv) refusal(t *testing.T, p principal.Principal, poolID uuid.UUID) string {
	t.Helper()
	before := e.tickets(t)
	check := e.svc.CheckRelayPool(ipCtx(t), p, poolID)
	require.ErrorIs(t, check, apperr.ErrNotFound)
	_, create := e.svc.CreateRelayTicket(ipCtx(t), p, poolID, uuid.New())
	require.ErrorIs(t, create, apperr.ErrNotFound)
	assert.Equal(t, check.Error(), create.Error())
	assert.Equal(t, before, e.tickets(t), "no ticket")
	return check.Error()
}

// A relay ticket names no session, resource, command or run, carries the
// client's address, lives 30s, goes to an online instance of the pool, is not
// audited and is spent once. An agent run gets one as its sponsor.
func TestCreateRelayTicket(t *testing.T) {
	e := newRelayEnv(t)
	second := dbtest.Instance(t, e.pool, e.a.OrgID, e.a.GatewayID)
	e.a.OnlineInstance(t, e.pool, second, session.RelayCapability)
	e.a.OnlineInstance(t, e.pool, e.a.OtherInstanceID, session.RelayCapability) // another pool
	ctx, target, clientIP := ipCtx(t), uuid.New(), netip.MustParseAddr("192.0.2.7")
	audits := e.count(t, "SELECT count(*) FROM audit_event")

	require.NoError(t, e.svc.CheckRelayPool(ctx, e.a.Principal(e.a.MemberID), e.a.GatewayID))
	assert.Zero(t, e.tickets(t), "a check issues no ticket")

	for name, p := range map[string]principal.Principal{"member": e.a.Principal(e.a.MemberID), "agent run": e.agentOf(t, e.a.MemberID)} {
		require.NoError(t, e.svc.CheckRelayPool(ctx, p, e.a.GatewayID), name)
		tk, err := e.svc.CreateRelayTicket(ctx, p, e.a.GatewayID, target)
		require.NoError(t, err, name)
		assert.Contains(t, []uuid.UUID{e.a.InstanceID, second}, tk.InstanceID, name)
		want := session.StreamTicket{ID: tk.ID, OrgID: e.a.OrgID, UserID: e.a.MemberID, InstanceID: tk.InstanceID, TargetServerID: target,
			Mode: "relay", ClientIP: clientIP, ExpiresAt: tk.ExpiresAt}
		assert.Equal(t, want, tk, name)

		var ttl float64
		require.NoError(t, e.sys.QueryRow(t.Context(),
			"SELECT extract(epoch FROM expires_at - now())::float8 FROM stream_ticket WHERE id = $1", tk.ID).Scan(&ttl))
		assert.Greater(t, ttl, 29.0, name)
		assert.LessOrEqual(t, ttl, 31.0, name)

		got, err := e.svc.LookupStreamTicket(t.Context(), e.a.OrgID, tk.InstanceID, tk.ID)
		require.NoError(t, err, name)
		assert.Equal(t, "relay", got.Mode, name)
		assert.Equal(t, clientIP, got.ClientIP, name)

		spent, err := e.svc.ConsumeStreamTicket(t.Context(), tk.ID)
		require.NoError(t, err, name)
		assert.Equal(t, want, spent, name)
		_, err = e.svc.ConsumeStreamTicket(t.Context(), tk.ID)
		require.ErrorIs(t, err, apperr.ErrNotFound, name)
	}
	assert.Equal(t, audits, e.count(t, "SELECT count(*) FROM audit_event"), "no audit")
}

// A pool of another organization, an unknown one, one with the relay off and
// one without an online instance are refused with the same error.
func TestRelayPoolNotFoundIsUniform(t *testing.T) {
	e := newRelayEnv(t)
	p := e.a.Principal(e.a.OwnerID)
	open := func(p principal.Principal, pool uuid.UUID) {
		t.Helper()
		require.NoError(t, e.svc.CheckRelayPool(ipCtx(t), p, pool))
		_, err := e.svc.CreateRelayTicket(ipCtx(t), p, pool, uuid.New())
		require.NoError(t, err)
	}
	open(p, e.a.GatewayID)
	open(e.b.Principal(e.b.OwnerID), e.b.GatewayID)

	want := e.refusal(t, p, uuid.New())
	assert.Equal(t, want, e.refusal(t, p, e.b.GatewayID), "another organization's pool")
	assert.Equal(t, want, e.refusal(t, p, e.a.OtherGatewayID), "never online")

	e.sql(t, "UPDATE gateway SET relay = false WHERE id = $1", e.a.GatewayID)
	assert.Equal(t, want, e.refusal(t, p, e.a.GatewayID), "relay off")
	e.sql(t, "UPDATE gateway SET relay = true WHERE id = $1", e.a.GatewayID)
	open(p, e.a.GatewayID)

	e.sql(t, "UPDATE gateway_instance SET last_seen_at = now() - interval '46 seconds' WHERE gateway_id = $1", e.a.GatewayID)
	assert.Equal(t, want, e.refusal(t, p, e.a.GatewayID), "offline")
}

// A pool whose online instances do not report RelayCapability is refused like
// an unknown one.
func TestRelayNeedsCapableInstance(t *testing.T) {
	e := newRelayEnv(t)
	p := e.a.Principal(e.a.MemberID)
	require.NoError(t, e.svc.CheckRelayPool(ipCtx(t), p, e.a.GatewayID))

	e.a.OnlineInstance(t, e.pool, e.a.InstanceID, "ssh", session.HostCertCapability)
	assert.Equal(t, e.refusal(t, p, uuid.New()), e.refusal(t, p, e.a.GatewayID))
}

// In a pool with one old and two new instances the tickets go to both new ones
// and never to the old one. The choice is random: 40 tickets miss one of the
// two with probability 2 * 0.5^40, below 2e-12.
func TestRelayPicksCapableInstance(t *testing.T) {
	e := newRelayEnv(t)
	old, second := dbtest.Instance(t, e.pool, e.a.OrgID, e.a.GatewayID), dbtest.Instance(t, e.pool, e.a.OrgID, e.a.GatewayID)
	e.a.OnlineInstance(t, e.pool, old, "ssh")
	e.a.OnlineInstance(t, e.pool, second, "ssh", session.RelayCapability)
	seen := map[uuid.UUID]bool{}
	for range 40 {
		tk, err := e.svc.CreateRelayTicket(ipCtx(t), e.a.Principal(e.a.MemberID), e.a.GatewayID, uuid.New())
		require.NoError(t, err)
		seen[tk.InstanceID] = true
	}
	assert.Equal(t, map[uuid.UUID]bool{e.a.InstanceID: true, second: true}, seen)
}
