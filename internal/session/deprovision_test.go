package session_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestTerminateUserSessions: in the caller's transaction, every open session
// of the user and of the agent runs the user sponsors gets a terminate
// request with the reason and a system session.terminate event; a session
// with an instance is notified only once the transaction commits, a
// rollback notifies nothing, a session without an instance gets no NOTIFY;
// a closed session, another member's and another organization's (also the
// same user's there) stay; a second call changes nothing.
func TestTerminateUserSessions(t *testing.T) {
	e := newTermEnv(t)
	ctx := t.Context()
	web := e.a.StartSession(t, e.pool, e.a.MemberID)
	closed := e.a.StartSession(t, e.pool, e.a.MemberID)
	// The run's session under another user id: only the run links it to the sponsor.
	run := dbtest.AgentRun(t, e.pool, e.a.OrgID, dbtest.Agent(t, e.pool, e.a.OrgID, e.a.MemberID, "claude"), 10, 2)
	agentSess := e.a.StartSession(t, e.pool, e.a.OtherMemberID)
	inB := e.b.StartSession(t, e.pool, e.b.MemberID)
	_, err := e.pool.Exec(ctx, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.b.OrgID, e.a.MemberID)
	require.NoError(t, err)
	sameUserInB := e.b.StartSession(t, e.pool, e.a.MemberID)
	for q, id := range map[string]uuid.UUID{
		"UPDATE session SET gateway_instance_id = NULL WHERE id = $1":              web,
		"UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1": closed,
	} {
		_, err := e.pool.Exec(ctx, q, id)
		require.NoError(t, err)
	}
	_, err = e.pool.Exec(ctx, "UPDATE session SET agent_run_id = $2 WHERE id = $1", agentSess, run)
	require.NoError(t, err)
	terminate := func(fail bool) (n int, err error) {
		err = dbx.InOrg(ctx, e.pool, e.a.OrgID, uuid.Nil, func(tx pgx.Tx) (err error) {
			if n, err = e.svc.TerminateUserSessions(ctx, tx, e.a.OrgID, e.a.MemberID, "deprovision"); err != nil {
				return err
			}
			assert.Empty(t, e.sent(t), "nothing before the commit")
			if fail {
				return errors.New("later step failed")
			}
			return nil
		})
		return n, err
	}

	_, err = terminate(true)
	require.Error(t, err)
	assert.Empty(t, e.sent(t), "a rollback notifies nothing")
	at, _ := e.requested(t, e.mine)
	assert.Nil(t, at, "a rollback requests nothing")

	n, err := terminate(false)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.ElementsMatch(t, []string{e.note(e.mine), e.note(agentSess)}, e.sent(t), "the web session has no instance; no org-B NOTIFY")
	for _, id := range []uuid.UUID{e.mine, web, agentSess} {
		at, reason := e.requested(t, id)
		assert.NotNil(t, at)
		require.NotNil(t, reason)
		assert.Equal(t, "deprovision", *reason)
		assert.Equal(t, []string{"deprovision"}, e.audits(t, id))
	}
	for name, id := range map[string]uuid.UUID{"closed": closed, "other member": e.foreign, "other org": inB, "same user, other org": sameUserInB} {
		at, _ := e.requested(t, id)
		assert.Nil(t, at, name)
	}
	var system int
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_event
		WHERE action = 'session.terminate' AND actor_kind = 'system' AND actor_user_id IS NULL`).Scan(&system))
	assert.Equal(t, 3, system)

	n, err = terminate(false)
	require.NoError(t, err)
	assert.Zero(t, n, "a second call changes nothing")
	assert.Empty(t, e.sent(t))
	assert.Equal(t, []string{"deprovision"}, e.audits(t, e.mine))
}
