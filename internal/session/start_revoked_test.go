package session

import (
	"context"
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
)

// terminate is a revoke of the sessions of the env's member in tx: it records the
// revoke, as internal/identity does (RecordSignOut), and runs TerminateUserSessions.
func (e env) terminate(tx pgx.Tx) error {
	if _, err := tx.Exec(bg, "UPDATE membership SET sessions_revoked_at = clock_timestamp() WHERE org_id = $1 AND user_id = $2", e.org, e.user); err != nil {
		return err
	}
	_, _, err := e.svc.TerminateUserSessions(bg, tx, e.org, e.user, "session_revoked")
	return err
}

// revokeSessions runs terminate in its own transaction; inTx runs inside it,
// before the commit.
func (e env) revokeSessions(t *testing.T, inTx func()) {
	t.Helper()
	require.NoError(t, dbx.InOrg(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
		if err := e.terminate(tx); err != nil {
			return err
		}
		inTx()
		return nil
	}))
}

// A revoke of the member's sessions ends the open ones and refuses a session
// whose user was authenticated at or before it, so one still in flight
// (authenticated, not yet recorded) does not survive; a session authenticated
// after the revoke, or without an authentication time (an older gateway), starts.
func TestStartAfterSessionsRevoked(t *testing.T) {
	e := setup(t)
	st := Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a, ClientIP: netip.MustParseAddr("10.0.0.1")}
	sessions := func() (n int) {
		require.NoError(t, e.sys.QueryRow(bg, "SELECT count(*) FROM session").Scan(&n))
		return n
	}

	now := func() time.Time { // the database clock, as AuthenticateUser stamps it
		at, err := e.svc.Now(bg)
		require.NoError(t, err)
		return at
	}
	st.AuthAt = now()
	_, err := e.svc.Start(bg, st)
	require.NoError(t, err, "no revoke yet")

	e.revokeSessions(t, func() {})
	_, err = e.svc.Start(bg, st)
	require.ErrorIs(t, err, ErrSessionsRevoked)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Equal(t, 1, sessions(), "a refused start records nothing")

	st.AuthAt = now()
	_, err = e.svc.Start(bg, st)
	require.NoError(t, err, "authenticated after the revoke")
	st.AuthAt = time.Time{}
	_, err = e.svc.Start(bg, st)
	require.NoError(t, err, "no authentication time")
	assert.Equal(t, 3, sessions())
}

// TestStartOfDisabledMember: no session of a disabled member starts, whenever the user
// was authenticated: before the member was disabled, while the transaction that disables
// went on, or at an unknown time. Once the member is enabled again sessions start.
func TestStartOfDisabledMember(t *testing.T) {
	e := setup(t)
	now := func() time.Time {
		at, err := e.svc.Now(bg)
		require.NoError(t, err)
		return at
	}
	set := func(tx pgx.Tx, membership string) error {
		_, err := tx.Exec(bg, "UPDATE membership SET "+membership+" WHERE org_id = $1 AND user_id = $2", e.org, e.user)
		return err
	}
	before, meanwhile := now(), time.Time{}
	require.NoError(t, dbx.InOrg(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
		// what identity.Deprovision writes first
		if err := set(tx, "disabled_at = now(), disabled_reason = 'scim', sessions_revoked_at = clock_timestamp()"); err != nil {
			return err
		}
		meanwhile = now()
		_, _, err := e.svc.TerminateUserSessions(bg, tx, e.org, e.user, "deprovision")
		return err
	}))

	st := Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a, ClientIP: netip.MustParseAddr("10.0.0.1")}
	for name, tc := range map[string]struct {
		at   time.Time
		want error
	}{"before": {before, ErrSessionsRevoked}, "meanwhile": {meanwhile, errNotMember}, "after": {now(), errNotMember}, "unknown": {time.Time{}, errNotMember}} {
		st.AuthAt = tc.at
		_, err := e.svc.Start(bg, st)
		assert.ErrorIs(t, err, tc.want, name)
	}
	var sessions int
	require.NoError(t, e.sys.QueryRow(bg, "SELECT count(*) FROM session").Scan(&sessions))
	assert.Zero(t, sessions)

	require.NoError(t, dbx.InOrg(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error { return set(tx, "disabled_at = NULL, disabled_reason = NULL") }))
	st.AuthAt = now()
	_, err := e.svc.Start(bg, st)
	require.NoError(t, err, "control: enabled again")
}

// A start that races a revoke waits for the revoke's commit and then sees
// it: the session the revoke could not end yet is refused, not recorded.
func TestStartWaitsForConcurrentRevoke(t *testing.T) {
	e := setup(t)
	at, err := e.svc.Now(bg)
	require.NoError(t, err)
	st := Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
		ClientIP: netip.MustParseAddr("10.0.0.1"), AuthAt: at}
	done := make(chan error, 1)
	e.revokeSessions(t, func() {
		go func() { _, err := e.svc.Start(bg, st); done <- err }()
		select {
		case err := <-done:
			t.Fatalf("the start did not wait for the revoke: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
	})
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrSessionsRevoked)
	case <-time.After(10 * time.Second):
		t.Fatal("the start never ended")
	}
}

// The revoke paths lock the membership, then the user's agent runs
// (Deprovision, RevokeSessions); Start takes them in the same order
// (checkRevoked before p.Guard, whose agent guard locks the run). A start
// racing a revoke therefore never deadlocks: both commit, and the revoke ends
// the session the start recorded.
func TestStartLockOrderMatchesRevoke(t *testing.T) {
	e := setup(t)
	run := dbtest.AgentRun(t, e.pool, e.org, dbtest.Agent(t, e.pool, e.org, e.user, "claude"), 10, 2)
	at, err := e.svc.Now(bg)
	require.NoError(t, err)
	locked := make(chan struct{})
	st := Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
		ClientIP: netip.MustParseAddr("10.0.0.1"), AuthAt: at, Guard: func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT 1 FROM agent_run WHERE id = $1 FOR UPDATE", run); err != nil {
				return err
			}
			close(locked)
			time.Sleep(500 * time.Millisecond) // the revoke runs meanwhile
			return nil
		}}
	revoked := make(chan error, 1)
	go func() {
		<-locked
		revoked <- dbx.InOrg(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
			if err := e.terminate(tx); err != nil {
				return err
			}
			_, err := tx.Exec(bg, "UPDATE agent_run SET expires_at = expires_at WHERE id = $1", run)
			return err
		})
	}()
	id, err := e.svc.Start(bg, st)
	require.NoError(t, err, "the start commits")
	require.NoError(t, <-revoked, "the revoke commits")
	var requested bool
	require.NoError(t, e.sys.QueryRow(bg, "SELECT terminate_requested_at IS NOT NULL FROM session WHERE id = $1", id).Scan(&requested))
	assert.True(t, requested, "the revoke ends the session the start recorded")
}
