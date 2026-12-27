package session_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestSettleFreshLostSession: a list that the gateway wrote before a session started does
// not decide about it, the next one does.
func TestSettleFreshLostSession(t *testing.T) {
	e := newTermEnv(t)
	e.lose(t)
	e.settle(t)
	require.Equal(t, "lost", e.state(t, e.mine))
	e.settle(t, e.mine)
	assert.Equal(t, "open", e.state(t, e.mine))
	require.Equal(t, "lost", e.state(t, e.foreign))
	e.exec(t, "UPDATE session SET started_at = now() - interval '121 seconds' WHERE id = $1", e.foreign)
	e.settle(t, e.mine)
	assert.Equal(t, "gateway_lost", e.state(t, e.foreign), "not named after its first 2 minutes")
}

// TestSettleLateList: the database hangs, so the server handles a list 90 seconds after the
// gateway wrote it. A session that started right after that is missing in it, and is not over.
func TestSettleLateList(t *testing.T) {
	e := newTermEnv(t)
	started := func(ago string) {
		e.exec(t, "UPDATE session SET started_at = now() - $2::interval WHERE id = $1", e.mine, ago)
	}
	forget := func() {
		require.NoError(t, e.svc.ForgetLost(t.Context(), e.a.OrgID, e.a.InstanceID, []uuid.UUID{e.foreign}))
	}
	started("90 seconds")
	e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour' WHERE id = $1", e.foreign)
	e.settle(t)
	assert.Equal(t, "open", e.state(t, e.mine))
	assert.Equal(t, "gateway_lost", e.state(t, e.foreign), "an older one that is missing too")
	e.lose(t)
	e.settle(t, e.foreign)
	forget()
	assert.Equal(t, "lost", e.state(t, e.mine))
	e.settle(t, e.mine, e.foreign)
	assert.Equal(t, "open", e.state(t, e.mine), "the next list names it")

	started("121 seconds")
	e.lose(t)
	forget()
	assert.Equal(t, "gateway_lost", e.state(t, e.mine), "control")
}

// TestSettleVeryLateList: a list that is older than listDelay ends a session that goes on.
// The next one opens it again, and a request to end it reaches the gateway. A real end
// stays, whoever names the session, and so do the sessions of others.
func TestSettleVeryLateList(t *testing.T) {
	e := newTermEnv(t)
	other, old, inB := e.a.StartSession(t, e.pool, e.a.MemberID), e.a.StartSession(t, e.pool, e.a.MemberID), e.b.StartSession(t, e.pool, e.b.MemberID)
	e.exec(t, "UPDATE session SET gateway_instance_id = $2 WHERE id = $1", other, dbtest.Instance(t, e.pool, e.a.OrgID, e.a.GatewayID))
	e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour'")
	e.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'gateway_lost' WHERE id = ANY($1)", []uuid.UUID{other, inB})
	e.exec(t, "UPDATE session SET ended_at = now() - interval '61 minutes', end_reason = 'gateway_lost' WHERE id = $1", old)
	e.exec(t, "UPDATE session SET terminate_requested_at = now() WHERE id = $1", e.mine)
	before := e.ofB(t)
	e.settle(t)
	require.Equal(t, "gateway_lost", e.state(t, e.mine))
	require.NoError(t, e.svc.End(t.Context(), e.a.OrgID, e.a.InstanceID, e.foreign, "closed", nil, nil))

	e.settle(t, e.mine, e.foreign, other, old, inB)
	assert.Equal(t, "gateway_lost", e.state(t, old), "over for an hour")
	assert.Equal(t, "open", e.state(t, e.mine))
	assert.Equal(t, []string{"session.end gateway", "session.found gateway"}, e.events(t, e.mine))
	assert.Equal(t, []uuid.UUID{e.mine}, e.settle(t, e.mine), "somebody had asked to end it")
	assert.Equal(t, "closed", e.state(t, e.foreign), "its real end")
	assert.Equal(t, "gateway_lost", e.state(t, other), "of another instance")
	assert.Equal(t, before, e.ofB(t))
}

// TestSettleDuringSignOut: a lost session that a sign-out is asking to end at that moment is
// open again with the next heartbeat, which asks the gateway to end it.
func TestSettleDuringSignOut(t *testing.T) {
	e := newTermEnv(t)
	e.lose(t)
	require.NoError(t, dbx.InOrg(t.Context(), e.pool, e.a.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		asked, away, err := e.svc.TerminateUserSessions(t.Context(), tx, e.a.OrgID, e.a.MemberID, "idp")
		assert.Equal(t, [2]int{1, 1}, [2]int{asked, away})
		assert.Empty(t, e.settle(t, e.mine, e.foreign))
		assert.Equal(t, "lost", e.state(t, e.mine))
		assert.Equal(t, "open", e.state(t, e.foreign), "the others do not wait for it")
		return err
	}))
	assert.Equal(t, []uuid.UUID{e.mine}, e.settle(t, e.mine, e.foreign))
	assert.Equal(t, "open", e.state(t, e.mine))
	assert.Equal(t, []string{"session.end system", "session.terminate system", "session.found gateway"}, e.events(t, e.mine))
}

// TestSettleDoesNotWait: a lost session that somebody else is changing is left to the next heartbeat.
func TestSettleDoesNotWait(t *testing.T) {
	e := newTermEnv(t)
	e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour'")
	e.lose(t)
	tx, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(t.Context(), "SELECT FROM session WHERE id = ANY($1) FOR UPDATE", []uuid.UUID{e.mine, e.foreign})
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "SELECT set_config('idle_in_transaction_session_timeout', '10s', true)") // who waits fails
	require.NoError(t, err)
	e.settle(t, e.mine)
	assert.Equal(t, "lost", e.state(t, e.mine))
	assert.Equal(t, "lost", e.state(t, e.foreign))
	require.NoError(t, tx.Rollback(t.Context()))
	e.settle(t, e.mine)
	assert.Equal(t, "open", e.state(t, e.mine))
	assert.Equal(t, "gateway_lost", e.state(t, e.foreign))
}
