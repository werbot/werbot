package session

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// queue takes the queue of user in org in tx.
func queue(t *testing.T, tx pgx.Tx, how string, org, user uuid.UUID) {
	t.Helper()
	_, err := tx.Exec(bg, "SELECT pg_advisory_xact_lock"+how+"(support_end_queue($1, $2))", org, user)
	require.NoError(t, err)
}

// openTx is a transaction on a connection of its own.
func (e env) openTx(t *testing.T) pgx.Tx {
	t.Helper()
	conn, err := pgxpool.NewWithConfig(bg, e.sys.Config())
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	tx, err := conn.Begin(bg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// free reports whether sql, a lock with NOWAIT, gets it.
func (e env) free(t *testing.T, sql string, args ...any) bool {
	t.Helper()
	tx := e.openTx(t)
	defer tx.Rollback(bg) //nolint:errcheck // only looks
	_, err := tx.Exec(bg, sql, args...)
	if err != nil {
		require.ErrorContains(t, err, "55P03")
	}
	return err == nil
}

// waits waits until n transactions of this database wait for an advisory lock.
func (e env) waits(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var got int
		err := dbtest.LoginPool(t, e.pool).QueryRow(bg, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&got)
		return err == nil && got == n
	}, 20*time.Second, 5*time.Millisecond)
}

// TestStartOfSupportQueues: a start of support locks the account, then stands in the
// queue, and has not locked the membership yet. It passes nobody who waits there,
// although it could share the lock with whoever has it, and it sees what happened
// before its turn. A regular member queues as well.
func TestStartOfSupportQueues(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	e.started(t, e.support)

	shared, end := e.openTx(t), e.openTx(t)
	queue(t, shared, "_shared", e.org, e.support)
	e.started(t, e.support) // control: starts share the queue
	ended := make(chan error, 1)
	go func() {
		_, err := end.Exec(bg, "SELECT pg_advisory_xact_lock(support_end_queue($1, $2))", e.org, e.support)
		ended <- err
	}()
	e.waits(t, 1)
	started := make(chan error, 1)
	go func() {
		_, err := e.tryStart(t, e.support, nil)
		started <- err
	}()
	e.waits(t, 2)
	assert.Empty(t, started, "it does not pass the end")
	const membership = "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE NOWAIT"
	assert.False(t, e.free(t, "SELECT FROM users WHERE id = $1 FOR UPDATE NOWAIT", e.support), "the account is locked")
	assert.True(t, e.free(t, membership, e.org, e.support), "the membership is not")

	require.NoError(t, shared.Commit(bg))
	require.NoError(t, <-ended)
	assert.Empty(t, started, "the end has the queue")
	queue(t, end, "", e.org, e.user)
	member := make(chan error, 1)
	go func() {
		_, err := e.tryStart(t, e.user, nil)
		member <- err
	}()
	e.waits(t, 2)

	_, err := end.Exec(bg, "WITH m AS (DELETE FROM membership WHERE support_request_id = $1) UPDATE support_access_request SET status = 'revoked' WHERE id = $1", e.request)
	require.NoError(t, err)
	require.NoError(t, end.Commit(bg))
	require.ErrorIs(t, <-started, errNotMember)
	require.NoError(t, <-member)
	var sessions int
	require.NoError(t, e.sys.QueryRow(bg, "SELECT count(*) FROM session").Scan(&sessions))
	assert.Equal(t, 3, sessions, "the start that waited left none")
}

// TestWaitedStartSeesNewAccess: while a start waits, the access ends and the next one
// of the person begins. The sign-in from before does not open a session in it.
func TestWaitedStartSeesNewAccess(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	end := e.openTx(t)
	queue(t, end, "", e.org, e.support)
	started := make(chan error, 1)
	go func() {
		_, err := e.tryStart(t, e.support, nil)
		started <- err
	}()
	e.waits(t, 1)
	dbtest.EndSupport(t, e.pool, e.request)
	next := dbtest.AskSupport(t, e.pool, e.request)
	dbtest.GrantSupport(t, e.pool, next)
	e.exec(t, "UPDATE membership SET sessions_revoked_at = clock_timestamp() WHERE support_request_id = $1", next) // as AddSupportMember
	require.NoError(t, end.Commit(bg))
	require.ErrorIs(t, <-started, ErrSessionsRevoked)
	e.started(t, e.support) // control: a new sign-in does
}

// TestWaitedStartSeesMember: while a start of support waits, the access ends and the
// person becomes a regular member, whose row somebody has who waits for the queue. The
// start does not wait for the row, which would be a deadlock: the person signs in again.
func TestWaitedStartSeesMember(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	end, member := e.openTx(t), e.openTx(t)
	queue(t, end, "", e.org, e.support)
	started := make(chan error, 1)
	go func() {
		_, err := e.tryStart(t, e.support, nil)
		started <- err
	}()
	e.waits(t, 1)
	dbtest.EndSupport(t, e.pool, e.request)
	e.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.org, e.support)
	_, err := member.Exec(bg, "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", e.org, e.support)
	require.NoError(t, err)
	require.NoError(t, end.Commit(bg))
	require.ErrorIs(t, <-started, ErrSessionsRevoked)
	require.NoError(t, member.Rollback(bg))
	e.started(t, e.support) // control: a new sign-in does
}

// TestStartQueuesAlways: a start waits in the queue of the account and in that of the
// organization, also when the gateway does not say when its user signed in, and reads the
// membership after that.
func TestStartQueuesAlways(t *testing.T) {
	e := setup(t)
	now, err := e.svc.Now(bg)
	require.NoError(t, err)
	for name, at := range map[string]time.Time{"signed in now": now, "no time": {}} {
		for what, org := range map[string]uuid.UUID{"account": uuid.Nil, "organization": e.org} {
			t.Run(name+", "+what, func(t *testing.T) {
				start := func() error {
					_, err := e.svc.Start(bg, Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
						ClientIP: netip.MustParseAddr("10.0.0.1"), AuthAt: at})
					return err
				}
				require.NoError(t, start(), "control")
				end := e.openTx(t)
				queue(t, end, "", org, e.user)
				started := make(chan error, 1)
				go func() { started <- start() }()
				e.waits(t, 1)
				_, err := end.Exec(bg, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", e.user)
				require.NoError(t, err)
				require.NoError(t, end.Commit(bg))
				require.ErrorIs(t, <-started, errNotMember)
				e.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", e.user)
			})
		}
	}
}

// TestSignInBeforeMembership: a sign-in from before the person joined, for example from an
// earlier membership that was removed, opens no session. A new one does.
func TestSignInBeforeMembership(t *testing.T) {
	e := setup(t)
	before, err := e.svc.Now(bg)
	require.NoError(t, err)
	e.exec(t, "DELETE FROM membership WHERE user_id = $1", e.user)
	e.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.org, e.user)
	_, err = e.svc.Start(bg, Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
		ClientIP: netip.MustParseAddr("10.0.0.1"), AuthAt: before})
	require.ErrorIs(t, err, ErrSessionsRevoked)
	e.started(t, e.user)
}
