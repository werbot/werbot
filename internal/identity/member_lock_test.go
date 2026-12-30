package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// An admin removes a member while a run of the member's agent is starting
// (the agent locked KEY SHARE, as AgentGate does): the removal locks the
// member's agents before its cascade reaches their sessions, so the run
// start still locks its session (as LockRunSession does) without a deadlock,
// and the removal completes after it.
func TestRemoveMemberWaitsForRunStart(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")
	agent, session := agentSession(t, pool, org, bob)

	require.NoError(t, runStartDuring(t, pool, agent, session, func() error { return svc.RemoveMember(ctx, bob) }))
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1", bob))
}

// The same for a member who deletes the account: the deletion locks the
// user's agents before its cascade reaches their sessions.
func TestAccountDeletionWaitsForRunStart(t *testing.T) {
	svc, pool, q := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, org, "bob", principal.RoleAdmin)
	ctx, _ := loginCtx(t, svc, "bob")
	agent, session := agentSession(t, pool, org, bob)
	token := deletionToken(ctx, t, svc, q)

	require.NoError(t, runStartDuring(t, pool, agent, session, func() error { return svc.ConfirmAccountDeletion(ctx, token) }))
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM users WHERE id = $1", bob))
}

// An admin removes a member (the membership locked, then the member's
// agents, as RemoveMember orders them) while the member deletes the
// account: the deletion locks the user's memberships before the agents, so
// the removal still locks the agents without a deadlock, and the deletion
// completes after it.
func TestAccountDeletionWaitsForMemberRemoval(t *testing.T) {
	svc, pool, q := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, org, "bob", principal.RoleAdmin)
	ctx, _ := loginCtx(t, svc, "bob")
	agentSession(t, pool, org, bob)
	token := deletionToken(ctx, t, svc, q)

	require.NoError(t, lockedDuring(t, pool, func() error { return svc.ConfirmAccountDeletion(ctx, token) },
		"the removal locks the agents without a deadlock",
		lock("SELECT 1 FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", org, bob),
		lock("SELECT 1 FROM agent WHERE org_id = $1 AND sponsor_user_id = $2 ORDER BY id FOR UPDATE", org, bob)))
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM users WHERE id = $1", bob))
}

// A member becomes an owner after a change of that member has locked the owners. The next
// change of the organization sees the new owner, and waits before it locks one of them: the
// first change gets the member without a deadlock.
func TestChangesOfMembersPassInTurn(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	bob := seedUser(t, pool, org, "bob", principal.RoleMember) // before alice in the order of the owners
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	carol := seedUser(t, pool, org, "carol", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")

	require.NoError(t, lockedDuring(t, pool, func() error { return svc.RemoveMember(ctx, carol) },
		"the first change locks the member without a deadlock",
		func(tx pgx.Tx) error {
			owners, err := lockOwners(t.Context(), newStore(tx), org, bob)
			if err != nil {
				return err
			}
			require.Len(t, owners, 1, "control: bob is no owner yet")
			_, err = dbtest.SystemPool(t, pool).Exec(t.Context(), "UPDATE membership SET role = 'owner' WHERE org_id = $1 AND user_id = $2", org, bob)
			return err
		},
		lock("SELECT 1 FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", org, bob)))
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1", carol))
}

// An instance admin accepts an invitation while the account is being deleted
// (the user row locked, as deleteAccount does first): the acceptance waits
// for the user row before it refers to it, so the deletion ends without a
// deadlock and the acceptance then finds no account to join.
func TestAcceptInviteDuringAccountDeletion(t *testing.T) {
	s := newAdminStand(t)
	other := seedOrg(t, s.pool, "Other")
	var raw string
	require.NoError(t, pgx.BeginFunc(t.Context(), s.pool, func(tx pgx.Tx) (err error) {
		raw, err = issueToken(t.Context(), newStore(tx), tokenInvite, tokenClaims{OrgID: &other, Email: "alice@example.com", Role: principal.RoleMember})
		return err
	}))

	err := lockedDuring(t, s.pool, func() error { _, err := s.svc.AcceptInvite(s.ctx, AcceptInput{Token: raw}, "test"); return err },
		"the deletion ends without a deadlock",
		func(tx pgx.Tx) error { return ensureDeletable(t.Context(), tx, s.alice) },
		func(tx pgx.Tx) error { _, err := s.svc.DeleteUser(t.Context(), tx, "alice@example.com"); return err })
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "23503", pgErr.Code, "the account is gone; a deadlock would be 40P01")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.alice))
}

// agentSession seeds an agent of user and a live MCP session bound to it.
func agentSession(t *testing.T, pool *pgxpool.Pool, org, user uuid.UUID) (agent, session uuid.UUID) {
	t.Helper()
	agent = dbtest.Agent(t, pool, org, user, "claude")
	return agent, dbtest.Fixture{OrgID: org}.MCPSession(t, pool, user, agent)
}

// runStartDuring runs remove while a run start of agent is in flight: the
// agent locked KEY SHARE first, then session locked FOR SHARE, as startRun
// orders them. The run start must not deadlock; it returns remove's error.
func runStartDuring(t *testing.T, pool *pgxpool.Pool, agent, session uuid.UUID, remove func() error) error {
	t.Helper()
	return lockedDuring(t, pool, remove, "the run start locks its session without a deadlock",
		lock("SELECT 1 FROM agent WHERE id = $1 FOR KEY SHARE", agent),
		lock("SELECT 1 FROM cli_session WHERE id = $1 FOR SHARE", session))
}

// lockedDuring runs op while another transaction takes first, waits until op
// ends or waits on a lock, then takes second (which must not deadlock: why)
// and commits. It returns op's error.
func lockedDuring(t *testing.T, pool *pgxpool.Pool, op func() error, why string, first, second func(pgx.Tx) error) error {
	t.Helper()
	bg := context.Background()
	tx, err := pool.Begin(bg)
	require.NoError(t, err)
	defer tx.Rollback(bg) //nolint:errcheck // a no-op after Commit
	require.NoError(t, first(tx))

	done := make(chan error, 1)
	go func() { done <- op() }()
	endsOrWaits(t, pool, done)
	require.NoError(t, second(tx), why)
	require.NoError(t, tx.Commit(bg))
	return <-done
}

// endsOrWaits returns once the operation that sends its result to done has
// ended or some transaction of the database of pool waits on a lock.
func endsOrWaits(t *testing.T, pool *pgxpool.Pool, done <-chan error) {
	t.Helper()
	login := dbtest.LoginPool(t, pool) // sees the wait events of the app connections
	require.Eventually(t, func() bool {
		return len(done) > 0 || count(t, login, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0
	}, 10*time.Second, 10*time.Millisecond, "the operation ends or waits on a row lock")
}

// lock is a locking statement with args for lockedDuring.
func lock(query string, args ...any) func(pgx.Tx) error {
	return func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), query, args...)
		return err
	}
}

// count runs a count query with args.
func count(t *testing.T, pool *pgxpool.Pool, query string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}
