package session_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

func (e termEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// lose ends the sessions of the silent gateways of both organizations: gateway_lost.
func (e termEnv) lose(t *testing.T) {
	t.Helper()
	e.exec(t, "UPDATE gateway_instance SET last_seen_at = now() - interval '3 minutes', created_at = now() - interval '1 day'")
	_, err := e.svc.EndLost(t.Context(), session.EndLostAfter)
	require.NoError(t, err)
}

// settle is a heartbeat of the instance of A that runs active.
func (e termEnv) settle(t *testing.T, active ...uuid.UUID) (asked []uuid.UUID) {
	t.Helper()
	asked, err := e.svc.Settle(t.Context(), e.a.OrgID, e.a.InstanceID, active)
	require.NoError(t, err)
	return asked
}

// state is what the server says about session id: open, lost or its end reason.
func (e termEnv) state(t *testing.T, id uuid.UUID) (state string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT CASE WHEN lost_at IS NOT NULL THEN 'lost' WHEN ended_at IS NULL THEN 'open' ELSE end_reason END
		FROM session WHERE id = $1`, id).Scan(&state))
	return state
}

// events are the actions about session id by the journal, in their order.
func (e termEnv) events(t *testing.T, id uuid.UUID) (actions []string) {
	t.Helper()
	rows, err := e.sys.Query(t.Context(), `SELECT action || ' ' || actor_kind FROM audit_event
		WHERE action <> 'session.start' AND (target_id = $1 OR data->>'session_id' = $1) ORDER BY created_at, id`, id.String())
	require.NoError(t, err)
	actions, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return actions
}

// ofB is everything about the sessions of B.
func (e termEnv) ofB(t *testing.T) (digest string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT (SELECT coalesce(string_agg(s::text, ';' ORDER BY id), '') FROM session s WHERE org_id = $1)
		|| (SELECT count(*) FROM audit_event WHERE org_id = $1)`, e.b.OrgID).Scan(&digest))
	return digest
}

// TestSettleLostSessions: the heartbeat that names a lost session opens it again, one
// that does not leaves its end and forgets that it was lost. A second loss does the same.
// The sessions of another instance and of another organization stay as they are.
func TestSettleLostSessions(t *testing.T) {
	e := newTermEnv(t)
	other := e.a.StartSession(t, e.pool, e.a.MemberID)
	e.exec(t, "UPDATE session SET gateway_instance_id = $2 WHERE id = $1", other, dbtest.Instance(t, e.pool, e.a.OrgID, e.a.GatewayID))
	inB := e.b.StartSession(t, e.pool, e.b.MemberID)
	e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour'")
	e.lose(t)
	for _, id := range []uuid.UUID{e.mine, e.foreign, other, inB} {
		require.Equal(t, "lost", e.state(t, id))
	}
	before := e.ofB(t)

	assert.Empty(t, e.settle(t, e.mine, other, inB, uuid.New()), "nobody asked to end one")
	assert.Equal(t, "open", e.state(t, e.mine))
	assert.Equal(t, "gateway_lost", e.state(t, e.foreign), "the gateway does not run it")
	assert.Equal(t, "lost", e.state(t, other), "of an instance that is still away, whoever names it")
	assert.Equal(t, before, e.ofB(t), "the gateway of A names a session of B")
	assert.Equal(t, []string{"session.end system", "session.found gateway"}, e.events(t, e.mine))
	assert.Equal(t, []string{"session.end system"}, e.events(t, e.foreign))
	e.settle(t, e.mine, e.foreign)
	assert.Equal(t, "open", e.state(t, e.foreign), "the gateway runs it after all")
	e.lose(t)
	require.Equal(t, "lost", e.state(t, e.mine))
	e.settle(t, e.mine)
	assert.Equal(t, "open", e.state(t, e.mine))
	assert.Equal(t, "lost", e.state(t, other), "nor when nobody names it")
	require.NoError(t, e.svc.End(t.Context(), e.a.OrgID, e.a.InstanceID, e.mine, "closed", nil, nil))
	assert.Equal(t, "closed", e.state(t, e.mine))
	assert.Equal(t, []string{"session.end system", "session.found gateway", "session.end system", "session.found gateway", "session.end gateway"}, e.events(t, e.mine))
}

// TestForgetLost: a gateway that is turned away says which of its lost sessions it still
// runs. The others are over; nothing opens again and no event is written.
func TestForgetLost(t *testing.T) {
	e := newTermEnv(t)
	other := e.a.StartSession(t, e.pool, e.a.MemberID)
	e.exec(t, "UPDATE session SET gateway_instance_id = $2 WHERE id = $1", other, dbtest.Instance(t, e.pool, e.a.OrgID, e.a.GatewayID))
	e.b.StartSession(t, e.pool, e.b.MemberID)
	e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour'")
	e.lose(t)
	before := e.ofB(t)
	require.NoError(t, e.svc.ForgetLost(t.Context(), e.a.OrgID, e.a.InstanceID, []uuid.UUID{e.mine}))
	assert.Equal(t, "lost", e.state(t, e.mine))
	assert.Equal(t, "gateway_lost", e.state(t, e.foreign))
	assert.Equal(t, "lost", e.state(t, other), "of another instance")
	assert.Equal(t, before, e.ofB(t))
	assert.Equal(t, []string{"session.end system"}, e.events(t, e.mine))
	assert.Equal(t, []string{"session.end system"}, e.events(t, e.foreign))
}

// TestSettleWritesOnlyChanges: a heartbeat that changes nothing works on a connection that
// can only read, also while a request to end waits; one that has something to settle does not.
func TestSettleWritesOnlyChanges(t *testing.T) {
	e := newTermEnv(t)
	e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour', terminate_requested_at = now() WHERE id = $1", e.mine)
	cfg := e.pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	readOnly := session.New(pool)

	asked, err := readOnly.Settle(t.Context(), e.a.OrgID, e.a.InstanceID, []uuid.UUID{e.mine, e.foreign})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{e.mine}, asked)
	e.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'gateway_lost' WHERE id = $1", e.foreign)
	_, err = readOnly.Settle(t.Context(), e.a.OrgID, e.a.InstanceID, []uuid.UUID{e.mine})
	require.NoError(t, err, "one that is over and not named")
	_, err = readOnly.Settle(t.Context(), e.a.OrgID, e.a.InstanceID, []uuid.UUID{e.mine, e.foreign})
	require.ErrorContains(t, err, "read-only transaction", "control: one that is over and named")
	e.exec(t, "UPDATE session SET ended_at = NULL, end_reason = NULL WHERE id = $1", e.foreign)
	_, err = readOnly.Settle(t.Context(), e.a.OrgID, e.a.InstanceID, []uuid.UUID{e.foreign})
	require.ErrorContains(t, err, "read-only transaction", "control: a session that the gateway does not run")
	e.lose(t)
	_, err = readOnly.Settle(t.Context(), e.a.OrgID, e.a.InstanceID, []uuid.UUID{e.mine})
	require.ErrorContains(t, err, "read-only transaction", "control: a lost session")
}

// TestTerminateLost: a request to end a lost session is accepted, also the same one twice,
// and every heartbeat that names the session asks for it, with one event, until the gateway
// reports the end. A session that is over, one of a deleted instance and one of another
// organization take none.
func TestTerminateLost(t *testing.T) {
	e := newTermEnv(t)
	ctx := t.Context()
	inB := e.b.StartSession(t, e.pool, e.b.MemberID)
	over, orphan := e.a.StartSession(t, e.pool, e.a.MemberID), e.a.StartSession(t, e.pool, e.a.MemberID)
	e.lose(t)
	e.exec(t, "UPDATE session SET lost_at = NULL WHERE id = $1", over)
	e.exec(t, "UPDATE session SET gateway_instance_id = NULL WHERE id = $1", orphan)
	before := e.ofB(t)
	owner := principal.Principal{UserID: e.a.OwnerID, OrgID: e.a.OrgID, Role: principal.RoleOwner}

	require.NoError(t, e.svc.TerminateSession(ctx, owner, e.mine, "why"))
	require.NoError(t, e.svc.TerminateSession(ctx, owner, e.mine, "again"))
	for _, id := range []uuid.UUID{over, orphan} {
		require.ErrorIs(t, e.svc.TerminateSession(ctx, owner, id, "why"), session.ErrSessionEnded)
	}
	require.ErrorIs(t, e.svc.TerminateSession(ctx, owner, inB, "why"), apperr.ErrNotFound)
	assert.Equal(t, before, e.ofB(t))

	pending := func() (ids []uuid.UUID) {
		ids, err := e.svc.PendingTerminations(ctx, e.a.OrgID, e.a.InstanceID)
		require.NoError(t, err)
		return ids
	}
	assert.Equal(t, []uuid.UUID{e.mine}, pending(), "before the first heartbeat too")
	for range 3 {
		assert.Equal(t, []uuid.UUID{e.mine}, e.settle(t, e.foreign, e.mine))
	}
	assert.Equal(t, []string{"session.end system", "session.terminate user", "session.found gateway"}, e.events(t, e.mine))
	require.NoError(t, e.svc.End(ctx, e.a.OrgID, e.a.InstanceID, e.mine, "terminated", nil, nil))
	assert.Empty(t, e.settle(t, e.foreign, e.mine), "its end is on the way to the server or there")
	assert.Empty(t, pending())
}

// TestEndLostSession: the end that a gateway reports before its first heartbeat counts, once,
// with its counters, and a heartbeat that still names the session does not open it again.
func TestEndLostSession(t *testing.T) {
	e := newTermEnv(t)
	e.lose(t)
	require.ErrorIs(t, e.svc.End(t.Context(), e.b.OrgID, e.b.InstanceID, e.mine, "closed", nil, nil), apperr.ErrNotFound)
	require.Equal(t, "lost", e.state(t, e.mine))
	for _, reason := range []string{"closed", "again"} {
		require.NoError(t, e.svc.End(t.Context(), e.a.OrgID, e.a.InstanceID, e.mine, reason, &session.Counters{BytesUp: 7}, nil))
	}
	e.settle(t, e.mine)
	assert.Equal(t, "closed", e.state(t, e.mine))
	assert.Equal(t, []string{"session.end system", "session.end gateway"}, e.events(t, e.mine))
	var up int64
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT bytes_up FROM session WHERE id = $1", e.mine).Scan(&up))
	assert.EqualValues(t, 7, up)
}

// TestTerminateLostOfUser: a sign-out asks for the lost sessions too and tells how many
// sessions there are and how many of them are on a gateway that is away.
func TestTerminateLostOfUser(t *testing.T) {
	e := newTermEnv(t)
	e.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.b.OrgID, e.a.MemberID)
	e.b.StartSession(t, e.pool, e.a.MemberID)
	e.lose(t)
	online := dbtest.Instance(t, e.pool, e.a.OrgID, e.a.GatewayID)
	e.exec(t, "UPDATE gateway_instance SET last_seen_at = now() WHERE id = $1", online)
	open := e.a.StartSession(t, e.pool, e.a.MemberID)
	e.exec(t, "UPDATE session SET gateway_instance_id = $2 WHERE id = $1", open, online)
	before := e.ofB(t)
	signOut := func() (got [2]int) {
		t.Helper()
		require.NoError(t, dbx.InOrg(t.Context(), e.pool, e.a.OrgID, uuid.Nil, func(tx pgx.Tx) (err error) {
			got[0], got[1], err = e.svc.TerminateUserSessions(t.Context(), tx, e.a.OrgID, e.a.MemberID, "idp")
			return err
		}))
		return got
	}

	assert.Equal(t, [2]int{2, 1}, signOut())
	assert.Equal(t, [2]int{}, signOut(), "asked already")
	assert.Equal(t, before, e.ofB(t), "the same person in another organization")
	assert.Equal(t, []uuid.UUID{e.mine}, e.settle(t, e.mine, e.foreign))
	assert.Equal(t, "open", e.state(t, e.foreign), "another person")
}

// TestConfirmed: the answer to a request waits for the end that the gateway reports, not
// for a gateway that is away.
func TestConfirmed(t *testing.T) {
	e := newTermEnv(t)
	confirmed := func(id uuid.UUID) (bool, time.Duration) {
		start := time.Now()
		return e.svc.Confirmed(t.Context(), e.a.OrgID, id), time.Since(start)
	}
	e.exec(t, "UPDATE gateway_instance SET last_seen_at = now()")
	ok, took := confirmed(e.mine)
	assert.False(t, ok, "the gateway does not end it")
	assert.GreaterOrEqual(t, took, 3*time.Second)

	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = e.svc.End(t.Context(), e.a.OrgID, e.a.InstanceID, e.mine, "terminated", nil, nil)
	}()
	ok, took = confirmed(e.mine)
	assert.True(t, ok)
	assert.Less(t, took, 3*time.Second)

	e.lose(t)
	ok, took = confirmed(e.foreign)
	assert.False(t, ok, "ended by the server, not by the gateway")
	assert.Less(t, took, time.Second, "nobody waits for a gateway that is away")
	assert.False(t, e.svc.Confirmed(t.Context(), e.b.OrgID, e.mine), "of another organization")
}

// TestListLost: a lost session is in the list of the active ones, marked and counted, for
// who may see it, and not in that of the ended ones.
func TestListLost(t *testing.T) {
	e := newTermEnv(t)
	over := e.a.StartSession(t, e.pool, e.a.MemberID)
	e.lose(t)
	e.exec(t, "UPDATE session SET lost_at = NULL WHERE id = $1", over)
	open := e.a.StartSession(t, e.pool, e.a.MemberID)
	owner := principal.Principal{UserID: e.a.OwnerID, OrgID: e.a.OrgID, Role: principal.RoleOwner}
	member := principal.Principal{UserID: e.a.MemberID, OrgID: e.a.OrgID, Role: principal.RoleMember}
	list := func(p principal.Principal, status string) (away map[uuid.UUID]bool, page session.Page) {
		t.Helper()
		page, err := e.svc.ListSessionsPage(t.Context(), p, session.ListFilter{Status: status})
		require.NoError(t, err)
		away = map[uuid.UUID]bool{}
		for _, s := range page.Sessions {
			away[s.ID] = s.GatewayAway
		}
		return away, page
	}

	got, page := list(owner, "active")
	assert.Equal(t, map[uuid.UUID]bool{e.mine: true, e.foreign: true, open: false}, got)
	assert.Equal(t, [2]int{3, 2}, [2]int{page.Total, page.GatewayAway})
	got, page = list(member, "active")
	assert.Equal(t, map[uuid.UUID]bool{e.mine: true, open: false}, got)
	assert.Equal(t, 1, page.GatewayAway)
	got, page = list(owner, "ended")
	assert.Equal(t, map[uuid.UUID]bool{over: false}, got)
	assert.Zero(t, page.GatewayAway)
}
