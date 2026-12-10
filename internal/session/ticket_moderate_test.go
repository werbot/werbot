package session_test

import (
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// cookieSession inserts a browser session of userID and returns userID's
// principal on it.
func (e ticketEnv) cookieSession(t *testing.T, userID uuid.UUID) principal.Principal {
	t.Helper()
	p := e.a.Principal(userID)
	require.NoError(t, e.pool.QueryRow(t.Context(), `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES ($1, $2, $3, now() + interval '1 hour') RETURNING id`, []byte(uuid.NewString()), userID, e.a.OrgID).Scan(&p.SessionID))
	return p
}

func (e ticketEnv) moderate(t *testing.T, p principal.Principal, sessionID uuid.UUID) session.StreamTicket {
	t.Helper()
	tk, err := e.svc.CreateModerateTicket(ipCtx(t), p, sessionID, uuid.New())
	require.NoError(t, err)
	return tk
}

// A moderate ticket of another user's live terminal or stream session is
// bound to the session's instance, the caller and their cookie session, lives
// 30s and is not audited. An ended, exec or datagram session, one without an
// instance, another organization's and an unknown one are ErrNotFound; an
// agent principal is ErrPermissionDenied; none of them stores a ticket.
func TestCreateModerateTicket(t *testing.T) {
	e := newTicketEnv(t)
	ctx, target := ipCtx(t), uuid.New()
	bob := e.cookieSession(t, e.a.OtherMemberID)
	audits := e.count(t, "SELECT count(*) FROM audit_event")

	tk, err := e.svc.CreateModerateTicket(ctx, bob, e.mine, target)
	require.NoError(t, err)
	assert.Equal(t, "moderate", tk.Mode)
	assert.Equal(t, []uuid.UUID{e.a.OrgID, e.a.OtherMemberID, e.a.InstanceID, target}, []uuid.UUID{tk.OrgID, tk.UserID, tk.InstanceID, tk.TargetServerID})
	assert.Equal(t, &e.mine, tk.SessionID)
	assert.Nil(t, tk.ResourceID)
	assert.Equal(t, &bob.SessionID, tk.UserSessionID)
	assert.Equal(t, netip.MustParseAddr("192.0.2.7"), tk.ClientIP)
	var ttl float64
	require.NoError(t, e.pool.QueryRow(t.Context(), `SELECT extract(epoch FROM expires_at - now())::float8 FROM stream_ticket
		WHERE id = $1 AND mode = 'moderate'`, tk.ID).Scan(&ttl))
	assert.Greater(t, ttl, 29.0)
	assert.LessOrEqual(t, ttl, 31.0)
	assert.Equal(t, audits, e.count(t, "SELECT count(*) FROM audit_event"), "no audit")

	stream := e.a.StartSession(t, e.pool, e.a.MemberID)
	_, err = e.pool.Exec(ctx, "UPDATE session SET kind = 'stream' WHERE id = $1", stream)
	require.NoError(t, err)
	assert.Equal(t, &stream, e.moderate(t, e.a.Principal(e.a.AdminID), stream).SessionID, "a stream session")
	require.Equal(t, 2, e.tickets(t))

	ended, exec, datagram, orphan := e.a.StartSession(t, e.pool, e.a.MemberID), e.a.StartSession(t, e.pool, e.a.MemberID),
		e.a.StartSession(t, e.pool, e.a.MemberID), e.a.StartSession(t, e.pool, e.a.MemberID)
	require.NoError(t, e.svc.End(ctx, e.a.OrgID, e.a.InstanceID, ended, "closed", nil, nil))
	for sql, id := range map[string]uuid.UUID{
		"UPDATE session SET kind = 'exec', command = 'id' WHERE id = $1":        exec,
		"UPDATE session SET kind = 'datagram', target = 'dns:53' WHERE id = $1": datagram,
		"UPDATE session SET gateway_instance_id = NULL WHERE id = $1":           orphan,
	} {
		_, err = e.pool.Exec(ctx, sql, id)
		require.NoError(t, err)
	}
	for name, c := range map[string]struct {
		p  principal.Principal
		id uuid.UUID
	}{
		"ended":                        {bob, ended},
		"exec":                         {bob, exec},
		"datagram":                     {bob, datagram},
		"no instance":                  {bob, orphan},
		"another organization's owner": {e.b.Principal(e.b.OwnerID), e.mine},
		"unknown session":              {bob, uuid.New()},
	} {
		_, err := e.svc.CreateModerateTicket(ctx, c.p, c.id, target)
		require.ErrorIs(t, err, apperr.ErrNotFound, name)
	}

	agent := bob
	run := uuid.New()
	agent.AgentID, agent.RunID = &run, &run
	_, err = e.svc.CreateModerateTicket(ctx, agent, e.mine, target)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an agent principal")
	assert.Equal(t, 2, e.tickets(t))
}

// The owner of a session never gets a moderate ticket for it.
func TestModerateOwnSessionDenied(t *testing.T) {
	e := newTicketEnv(t)
	e.moderate(t, e.a.Principal(e.a.OtherMemberID), e.mine) // positive control: another user
	_, err := e.svc.CreateModerateTicket(ipCtx(t), e.a.Principal(e.a.MemberID), e.mine, uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound)
	_, err = e.svc.CreateModerateTicket(ipCtx(t), e.a.Principal(e.a.OwnerID), e.a.StartSession(t, e.pool, e.a.OwnerID), uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound, "the owner role does not lift it")
	assert.Equal(t, 1, e.tickets(t))
}

// Only the ticket's user, from the cookie session that got it, claims an
// unspent, unexpired moderate ticket for its session; the claim readdresses
// it to the claiming replica. Anything else is ErrNotFound and changes
// nothing; an agent principal is ErrPermissionDenied.
func TestClaimModerateTicketOtherUser(t *testing.T) {
	e := newTicketEnv(t)
	ctx := t.Context()
	bob := e.cookieSession(t, e.a.OtherMemberID)
	tk := e.moderate(t, bob, e.mine)
	noCookie := e.moderate(t, e.a.Principal(e.a.OtherMemberID), e.mine)
	observe, err := e.svc.CreateObserveTicket(ctx, e.a.Principal(e.a.MemberID), e.mine, uuid.New())
	require.NoError(t, err)
	agent := bob
	run := uuid.New()
	agent.AgentID, agent.RunID = &run, &run

	target := uuid.New()
	for name, c := range map[string]struct {
		p                   principal.Principal
		sessionID, ticketID uuid.UUID
	}{
		"another user":                         {e.cookieSession(t, e.a.AdminID), e.mine, tk.ID},
		"another session":                      {bob, e.foreign, tk.ID},
		"another cookie session":               {e.cookieSession(t, e.a.OtherMemberID), e.mine, tk.ID},
		"no cookie session":                    {e.a.Principal(e.a.OtherMemberID), e.mine, tk.ID},
		"an observe ticket":                    {e.a.Principal(e.a.MemberID), e.mine, observe.ID},
		"another organization":                 {e.b.Principal(e.b.OwnerID), e.mine, tk.ID},
		"another user, no cookie":              {e.a.Principal(e.a.AdminID), e.mine, noCookie.ID},
		"a cookie session, none in the ticket": {bob, e.mine, noCookie.ID},
	} {
		_, err := e.svc.ClaimModerateTicket(ctx, c.p, c.sessionID, c.ticketID, target)
		require.ErrorIs(t, err, apperr.ErrNotFound, name)
	}
	_, err = e.svc.ClaimModerateTicket(ctx, agent, e.mine, tk.ID, target)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an agent principal")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM stream_ticket WHERE target_server_id = $1", target), "unchanged")

	got, err := e.svc.ClaimModerateTicket(ctx, bob, e.mine, tk.ID, target)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{tk.ID, target, e.a.InstanceID}, []uuid.UUID{got.ID, got.TargetServerID, got.InstanceID})
	assert.Equal(t, "moderate", got.Mode)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM stream_ticket WHERE id = $1 AND target_server_id = $2", tk.ID, target))
	_, err = e.svc.ClaimModerateTicket(ctx, e.a.Principal(e.a.OtherMemberID), e.mine, noCookie.ID, target)
	require.NoError(t, err, "no cookie session on either side")

	spent := e.moderate(t, bob, e.mine)
	_, err = e.svc.ConsumeStreamTicket(ctx, spent.ID)
	require.NoError(t, err)
	_, err = e.svc.ClaimModerateTicket(ctx, bob, e.mine, spent.ID, target)
	require.ErrorIs(t, err, apperr.ErrNotFound, "spent")
	expired := e.moderate(t, bob, e.mine)
	e.expire(t, expired.ID, "1 second")
	_, err = e.svc.ClaimModerateTicket(ctx, bob, e.mine, expired.ID, target)
	require.ErrorIs(t, err, apperr.ErrNotFound, "expired")
}
