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
	_, err := e.sys.Exec(ctx, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.b.OrgID, e.a.MemberID)
	require.NoError(t, err)
	sameUserInB := e.b.StartSession(t, e.pool, e.a.MemberID)
	for q, id := range map[string]uuid.UUID{
		"UPDATE session SET gateway_instance_id = NULL WHERE id = $1":              web,
		"UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1": closed,
	} {
		_, err := e.sys.Exec(ctx, q, id)
		require.NoError(t, err)
	}
	_, err = e.sys.Exec(ctx, "UPDATE session SET agent_run_id = $2 WHERE id = $1", agentSess, run)
	require.NoError(t, err)
	terminate := func(fail bool) error {
		return dbx.InOrg(ctx, e.pool, e.a.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			if _, _, err := e.svc.TerminateUserSessions(ctx, tx, e.a.OrgID, e.a.MemberID, "deprovision"); err != nil {
				return err
			}
			assert.Empty(t, e.sent(t), "nothing before the commit")
			if fail {
				return errors.New("later step failed")
			}
			return nil
		})
	}

	require.Error(t, terminate(true))
	assert.Empty(t, e.sent(t), "a rollback notifies nothing")
	at, _ := e.requested(t, e.mine)
	assert.Nil(t, at, "a rollback requests nothing")

	require.NoError(t, terminate(false))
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
	system := func() (n int) {
		require.NoError(t, e.sys.QueryRow(ctx, `SELECT count(*) FROM audit_event
			WHERE action = 'session.terminate' AND actor_kind = 'system' AND actor_user_id IS NULL`).Scan(&n))
		return n
	}
	assert.Equal(t, 3, system())

	require.NoError(t, terminate(false))
	assert.Equal(t, 3, system(), "a second call changes nothing")
	assert.Empty(t, e.sent(t))
	assert.Equal(t, []string{"deprovision"}, e.audits(t, e.mine))
}

// TestTerminateOfDisabledMember: the sessions of a member who was disabled in the same
// transaction end without a wait for the user, whom the deletion of the account locks
// before the membership (identity ensureDeletable).
func TestTerminateOfDisabledMember(t *testing.T) {
	e := newTermEnv(t)
	held, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(t.Context()) //nolint:errcheck // ends the lock
	_, err = held.Exec(t.Context(), "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", e.a.MemberID)
	require.NoError(t, err)

	require.NoError(t, dbx.InOrg(t.Context(), e.pool, e.a.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		// what identity.Deprovision writes
		if _, err := tx.Exec(t.Context(), `SET LOCAL lock_timeout = '5s'; UPDATE membership
			SET disabled_at = now(), disabled_reason = 'scim', sessions_revoked_at = clock_timestamp()
			WHERE org_id = '`+e.a.OrgID.String()+"' AND user_id = '"+e.a.MemberID.String()+"'"); err != nil {
			return err
		}
		_, _, err := e.svc.TerminateUserSessions(t.Context(), tx, e.a.OrgID, e.a.MemberID, "deprovision")
		return err
	}))
	at, _ := e.requested(t, e.mine)
	assert.NotNil(t, at)
}
