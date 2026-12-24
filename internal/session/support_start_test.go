package session

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestSupportStartDecided: Start asks Support once for a session of support, in no
// transaction, and never for a regular member. A refusal leaves no session, no event and
// nothing of the guard; an access that ends during the decision starts nothing either.
func TestSupportStartDecided(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	run := dbtest.AgentRun(t, e.pool, e.org, dbtest.Agent(t, e.pool, e.org, e.support, "a1"), 10, 4)
	asked := 0
	start := func(user uuid.UUID, answer func() error) (uuid.UUID, error) {
		return e.svc.Start(bg, Start{OrgID: e.org, UserID: user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a, ClientIP: netip.MustParseAddr("10.0.0.1"),
			Guard: func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, "UPDATE agent_run SET actions = actions + 1 WHERE id = $1", run)
				return err
			},
			Support: func(context.Context) error { asked++; return answer() }})
	}
	state := func() (n [3]int) {
		require.NoError(t, e.sys.QueryRow(bg, `SELECT (SELECT count(*) FROM session), (SELECT count(*) FROM audit_event WHERE action = 'session.start'),
			(SELECT actions FROM agent_run WHERE id = $1)`, run).Scan(&n[0], &n[1], &n[2]))
		return n
	}
	refusal := errors.New("refused")
	_, err := start(e.user, func() error { return refusal })
	require.NoError(t, err, "a regular member")
	require.Zero(t, asked)
	require.Equal(t, [3]int{1, 1, 1}, state())

	_, err = start(e.support, func() error {
		_, err := e.sys.Exec(bg, "SELECT FROM membership WHERE user_id = $1 FOR UPDATE NOWAIT", e.support)
		require.NoError(t, err, "nothing is locked meanwhile")
		return refusal
	})
	require.ErrorIs(t, err, refusal)
	assert.Equal(t, 1, asked)
	assert.Equal(t, [3]int{1, 1, 1}, state())

	id, err := start(e.support, func() error { return nil })
	require.NoError(t, err)
	assert.Equal(t, 2, asked)
	assert.Equal(t, [3]int{2, 2, 2}, state())
	assert.Equal(t, &e.request, e.requestOf(t, id))

	_, err = start(e.support, func() error { dbtest.EndSupport(t, e.pool, e.request); return nil })
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Equal(t, 3, asked)
	var events int
	require.NoError(t, e.sys.QueryRow(bg, "SELECT count(*) FROM audit_event WHERE action = 'session.start'").Scan(&events))
	assert.Equal(t, 2, events)
}
