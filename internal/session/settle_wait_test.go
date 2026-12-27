package session_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	e.exec(t, "UPDATE session SET started_at = now() - interval '61 seconds' WHERE id = $1", e.foreign)
	e.settle(t, e.mine)
	assert.Equal(t, "gateway_lost", e.state(t, e.foreign), "not named after its first minute")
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
