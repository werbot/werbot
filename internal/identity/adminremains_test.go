package identity

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestAdminRemainsAsSignIn holds the condition of orgstate.AdminRemains and that
// of CreateSession together: an instance admin counts exactly when the password or
// the provider of the organization, whichever lets them in, opens a session that
// manages the installation.
func TestAdminRemainsAsSignIn(t *testing.T) {
	var counted int
	for i := range 1 << 5 {
		on := func(bit int) bool { return i&(1<<bit) != 0 }
		others, verified, owner, enforced, password := on(0), on(1), on(2), on(3), on(4)
		name := fmt.Sprintf("others=%t verified=%t owner=%t enforced=%t password=%t", others, verified, owner, enforced, password)
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			set := func(query string, args ...any) {
				t.Helper()
				_, err := pool.Exec(t.Context(), query, args...)
				require.NoError(t, err)
			}
			org := seedOrg(t, pool, "Acme")
			if others {
				seedOrg(t, pool, "Other")
			}
			role := map[bool]string{true: principal.RoleOwner, false: principal.RoleAdmin}[owner]
			carl := seedUser(t, pool, org, "carl", role)
			setInstanceAdmin(t, pool, carl, true)
			set("UPDATE users SET email = 'carl@bücher.example' WHERE id = $1", carl)
			set("UPDATE org_setting SET sso_enforced = $2 WHERE org_id = $1", org, enforced)
			set("INSERT INTO org_domain (org_id, domain, token, verified_at) VALUES ($1, 'xn--bcher-kva.example', repeat('x', 43), CASE WHEN $2 THEN now() END)", org, verified)
			if !password {
				set("UPDATE users SET password_hash = '' WHERE id = $1", carl)
			}

			manages := func(token string) bool {
				t.Helper()
				p, err := svc.AuthenticateSession(t.Context(), token)
				require.NoError(t, err)
				return p.InstanceAdmin
			}
			token, err := extLogin(t, svc, linkRef(pool, org, seedProvider(t, pool, org, "corp", true)), externalIn("sub-carl", "carl@bücher.example"))
			require.NoError(t, err)
			want := manages(token)
			res, err := svc.Login(t.Context(), "carl@bücher.example", testPassword, "test")
			if password && (owner || !enforced) {
				require.NoError(t, err)
				want = want || manages(res.Token)
			} else {
				require.ErrorIs(t, err, errInvalidCredentials)
			}

			var got bool
			require.NoError(t, dbx.System(t.Context(), pool, dbx.ReasonSession, func(tx pgx.Tx) (err error) {
				got, err = orgstate.AdminRemains(t.Context(), tx, uuid.Nil, uuid.Nil)
				return err
			}))
			assert.Equal(t, want, got)
			if got {
				counted++
			}
		})
	}
	assert.Equal(t, 27, counted, "not: another organization, no verified domain, and no way in with a password")
}

// TestDeleteAdminOfOnlyOrganization: in the only organization of the installation a
// sign-in through its provider manages the installation, so of two instance admins
// one may go although it requires the provider.
func TestDeleteAdminOfOnlyOrganization(t *testing.T) {
	s := newAdminStand(t)
	_, err := s.pool.Exec(t.Context(), "UPDATE org_setting SET sso_enforced = true WHERE org_id = $1", s.org)
	require.NoError(t, err)
	_, err = deleteUser(t.Context(), s.svc, "alice@example.com")
	require.NoError(t, err)
	_, err = deleteUser(t.Context(), s.svc, "bob@example.com")
	assert.EqualError(t, err, "last instance admin: another one must be able to manage the installation; that takes an enabled membership in an organization "+
		"that is not being deleted, and there a sign-in with a password or a verified email domain: failed precondition")
}

// TestInstanceAdminDeletionLockOrder: the installation is locked before the account.
// Who holds it, as the deletion of an organization by its owner does, still gets
// the row of the user.
func TestInstanceAdminDeletionLockOrder(t *testing.T) {
	s := newAdminStand(t)
	require.NoError(t, lockedDuring(t, s.pool, func() error { return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm) },
		"no deadlock and no wait for the account", lock("SELECT 1 FROM installation FOR UPDATE"),
		lock("SELECT 1 FROM users WHERE id = $1 FOR UPDATE NOWAIT", s.alice)))
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.alice))
}
