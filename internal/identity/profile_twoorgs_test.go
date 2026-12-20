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

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// join adds userID to orgID with role.
func join(t *testing.T, pool *pgxpool.Pool, orgID, userID uuid.UUID, role string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, $3)", orgID, userID, role)
	require.NoError(t, err)
}

// sessionIn opens a cookie session of userID in orgID and returns its token.
func sessionIn(t *testing.T, svc *Service, pool *pgxpool.Pool, userID, orgID uuid.UUID) (token string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
		token, err = svc.createSession(ctx, newStore(tx), userID, orgID, false, "test")
		return err
	}))
	return token
}

// cliRevokes maps the user and organization of every cli_session to its
// revoke_reason ("" is live).
func cliRevokes(t *testing.T, pool *pgxpool.Pool) map[[2]uuid.UUID]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT user_id, org_id, coalesce(revoke_reason, '') FROM cli_session")
	require.NoError(t, err)
	out := map[[2]uuid.UUID]string{}
	for rows.Next() {
		var user, org uuid.UUID
		var reason string
		require.NoError(t, rows.Scan(&user, &org, &reason))
		out[[2]uuid.UUID{user, org}] = reason
	}
	require.NoError(t, rows.Err())
	return out
}

// TestChangePasswordTwoOrgs: a member of two organizations changes the
// password in one; the user's other cookie sessions end and the CLI sessions
// are revoked in both, another user's sessions stay, and the audit event goes
// to the caller's organization.
func TestChangePasswordTwoOrgs(t *testing.T) {
	s := newCLIStand(t)
	acme, other := seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
	alice := seedUser(t, s.pool, acme, "alice", principal.RoleOwner)
	bob := seedUser(t, s.pool, other, "bob", principal.RoleOwner)
	join(t, s.pool, other, alice, principal.RoleMember)
	ctx, _ := loginCtx(t, s.svc, "alice") // session in Acme: the first membership
	aliceOther, bobOther := sessionIn(t, s.svc, s.pool, alice, other), sessionIn(t, s.svc, s.pool, bob, other)
	s.cliLogin(t, acme, alice)
	s.cliLogin(t, other, alice)
	s.cliLogin(t, other, bob)
	ends := recordRunEnds(s.svc)
	bg := context.Background()
	_, err := s.svc.AuthenticateSession(bg, aliceOther)
	require.NoError(t, err, "positive control: alice's session in Other is live")

	require.NoError(t, s.svc.ChangePassword(ctx, testPassword, "new correct horse"))

	_, err = s.svc.AuthenticateSession(bg, aliceOther)
	assert.ErrorIs(t, err, apperr.ErrUnauthenticated, "alice's session in Other ends")
	_, err = s.svc.CurrentSession(ctx)
	require.NoError(t, err, "the current session stays")
	_, err = s.svc.AuthenticateSession(bg, bobOther)
	require.NoError(t, err, "bob's session stays")
	assert.Equal(t, map[[2]uuid.UUID]string{
		{alice, acme}: "password_reset", {alice, other}: "password_reset", {bob, other}: "",
	}, cliRevokes(t, s.pool))
	assert.Len(t, ends.ids, 2, "the runs of both revoked CLI sessions end")
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE action = 'profile.password_change' AND org_id = $1", acme))
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE action = 'profile.password_change'"))
}

// TestAccountDeletionTwoOrgs: the sole-owner check of an account deletion
// sees every organization of the user, and the deletion locks the user's
// memberships in every organization before it waits on their agents.
func TestAccountDeletionTwoOrgs(t *testing.T) {
	svc, pool, q := newTestService(t)
	acme, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	seedUser(t, pool, acme, "alice", principal.RoleOwner)
	dave := seedUser(t, pool, acme, "dave", principal.RoleMember)
	join(t, pool, other, dave, principal.RoleOwner)
	agent := dbtest.Agent(t, pool, other, dave, "claude")
	ctx, _ := loginCtx(t, svc, "dave") // session in Acme: the first membership

	require.ErrorIs(t, svc.RequestAccountDeletion(ctx), apperr.ErrFailedPrecondition, "dave is the sole owner of Other")
	carol := seedUser(t, pool, other, "carol", principal.RoleOwner)
	token := deletionToken(ctx, t, svc, q) // positive control: Other has a second owner

	bg := context.Background()
	held, err := pool.Begin(bg)
	require.NoError(t, err)
	defer held.Rollback(bg) //nolint:errcheck // a no-op after Commit
	_, err = held.Exec(bg, "SELECT 1 FROM agent WHERE id = $1 FOR UPDATE", agent)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- svc.ConfirmAccountDeletion(ctx, token) }()
	login := dbtest.LoginPool(t, pool) // sees the queries of the app connections
	require.Eventually(t, func() bool {
		return count(t, login, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%FROM agent WHERE sponsor_user_id%'`) > 0
	}, 5*time.Second, 10*time.Millisecond, "the deletion waits on dave's agent in Other")
	assert.Equal(t, "55P03", lockNoWait(t, pool, other, dave), "the deletion holds dave's membership in Other")
	require.NoError(t, held.Commit(bg))
	require.NoError(t, <-done)

	assert.Zero(t, count(t, pool, "SELECT count(*) FROM users WHERE id = $1", dave))
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1", dave))
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", other, carol))
	for _, action := range []string{"profile.deletion_request", "profile.delete"} {
		assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM audit_event WHERE action = $1 AND org_id = $2", action, acme), action)
		assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM audit_event WHERE action = $1", action), action+" only in the caller's organization")
	}
}

// TestUpdateEmailRevokesCLISessions: a new email revokes the user's CLI
// sessions in every organization with the reason email_changed and ends their
// agent runs; the session of the caller and another user's stay, and a name
// change alone revokes none.
func TestUpdateEmailRevokesCLISessions(t *testing.T) {
	s := newCLIStand(t)
	acme, other := seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
	alice := seedUser(t, s.pool, acme, "alice", principal.RoleOwner)
	bob := seedUser(t, s.pool, other, "bob", principal.RoleOwner)
	join(t, s.pool, other, alice, principal.RoleMember)
	token := s.cliLogin(t, acme, alice).AccessToken
	s.cliLogin(t, other, alice)
	s.cliLogin(t, other, bob)
	ends := recordRunEnds(s.svc)
	cli := principal.With(t.Context(), s.asBearer(t, token, principal.RoleOwner))
	browser, _ := loginCtx(t, s.svc, "alice")
	live := map[[2]uuid.UUID]string{{alice, acme}: "", {alice, other}: "", {bob, other}: ""}

	_, err := s.svc.UpdateProfile(browser, "Alice New", "alice@example.com", "")
	require.NoError(t, err)
	require.Equal(t, live, cliRevokes(t, s.pool), "a name change")

	_, err = s.svc.UpdateProfile(cli, "Alice New", "alice.new@example.com", testPassword)
	require.NoError(t, err)
	live[[2]uuid.UUID{alice, other}] = "email_changed"
	assert.Equal(t, live, cliRevokes(t, s.pool), "from a CLI session: every one but its own")

	require.Len(t, ends.ids, 1, "the run of the revoked CLI session ends")
	assert.Equal(t, []string{"email_changed"}, ends.reasons)

	_, err = s.svc.UpdateProfile(browser, "Alice New", "alice@example.com", testPassword)
	require.NoError(t, err)
	live[[2]uuid.UUID{alice, acme}] = "email_changed"
	assert.Equal(t, live, cliRevokes(t, s.pool), "from the browser: every one")
}

// lockNoWait tries to lock the membership of userID in orgID without
// waiting and returns the SQLSTATE of the refusal ("" when it got the lock).
func lockNoWait(t *testing.T, pool *pgxpool.Pool, orgID, userID uuid.UUID) string {
	t.Helper()
	bg := context.Background()
	tx, err := pool.Begin(bg)
	require.NoError(t, err)
	defer tx.Rollback(bg) //nolint:errcheck // read-only probe
	_, err = tx.Exec(bg, "SELECT 1 FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE NOWAIT", orgID, userID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	require.NoError(t, err)
	return ""
}

// TestUpdateEmailTwoOrgs: a member of two organizations changes the email in
// one; the user's other cookie sessions end in both, the current one and
// another user's sessions stay, and the audit event goes to the caller's
// organization. A name change alone keeps every session.
func TestUpdateEmailTwoOrgs(t *testing.T) {
	svc, pool, _ := newTestService(t)
	acme, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	alice := seedUser(t, pool, acme, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, other, "bob", principal.RoleOwner)
	join(t, pool, other, alice, principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice") // session in Acme: the first membership
	_, aliceAcme := loginCtx(t, svc, "alice")
	aliceOther, bobOther := sessionIn(t, svc, pool, alice, other), sessionIn(t, svc, pool, bob, other)
	bg := context.Background()

	_, err := svc.UpdateProfile(ctx, "Alice New", "alice@example.com", "")
	require.NoError(t, err)
	_, err = svc.AuthenticateSession(bg, aliceOther)
	require.NoError(t, err, "positive control: a name change keeps alice's session in Other")

	_, err = svc.UpdateProfile(ctx, "Alice New", "alice.new@example.com", testPassword)
	require.NoError(t, err)
	for name, token := range map[string]string{"Acme": aliceAcme, "Other": aliceOther} {
		_, err = svc.AuthenticateSession(bg, token)
		assert.ErrorIs(t, err, apperr.ErrUnauthenticated, "alice's other session in %s ends", name)
	}
	_, err = svc.CurrentSession(ctx)
	require.NoError(t, err, "the current session stays")
	_, err = svc.AuthenticateSession(bg, bobOther)
	require.NoError(t, err, "bob's session stays")
	assert.Equal(t, 2, count(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'profile.update' AND org_id = $1", acme))
	assert.Equal(t, 2, count(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'profile.update'"))
}
