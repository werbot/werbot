package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// passwordOrg is the organization of the session that the password of login opens.
func passwordOrg(t *testing.T, svc *Service, login string) uuid.UUID {
	t.Helper()
	ctx, _ := loginCtx(t, svc, login)
	p, err := principal.Require(ctx)
	require.NoError(t, err)
	return p.OrgID
}

// refusedPassword checks that the password of login opens no session and
// answers as a wrong one.
func refusedPassword(t *testing.T, svc *Service, pool *pgxpool.Pool, login, why string) {
	t.Helper()
	sessions := func() int { return count(t, pool, "SELECT count(*) FROM user_session") }
	before := sessions()
	for _, password := range []string{testPassword, "wrong horse battery"} {
		res, err := svc.Login(context.Background(), login+"@example.com", password, "test")
		require.ErrorIs(t, err, errInvalidCredentials, "%s: %s", why, login)
		assert.Equal(t, LoginResult{}, res, why)
	}
	assert.Equal(t, before, sessions(), why)
}

// TestPasswordLoginSkipsSSOEnforcedOrg: a password opens a session only in an
// organization that does not enforce SSO, or as its owner; without one the
// answer is that of a wrong password, also with a second factor or a disabled
// membership.
func TestPasswordLoginSkipsSSOEnforcedOrg(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	for login, role := range map[string]string{"olga": principal.RoleOwner, "adam": principal.RoleAdmin, "mem": principal.RoleMember,
		"both": principal.RoleMember, "factor": principal.RoleMember, "off": principal.RoleMember} {
		seedUser(t, pool, a, login, role)
	}
	join(t, pool, b, userID(t, svc, "both"), principal.RoleMember)
	for _, login := range []string{"olga", "adam", "mem", "both"} {
		require.Equal(t, a, passwordOrg(t, svc, login), "control, the setting is off: %s", login)
	}

	enforceSSO(t, pool, a, true)
	dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, userID(t, svc, "factor"))
	disable(t, pool, a, userID(t, svc, "off"))
	assert.Equal(t, a, passwordOrg(t, svc, "olga"), "an owner")
	assert.Equal(t, b, passwordOrg(t, svc, "both"), "the other organization")
	for _, login := range []string{"adam", "mem", "factor", "off"} {
		refusedPassword(t, svc, pool, login, "only A")
	}
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM one_time_token"), "no second factor is asked")

	enforceSSO(t, pool, a, false)
	assert.Equal(t, a, passwordOrg(t, svc, "mem"), "off again")
}

// TestSSOEnforcedLostProviderSignIn: with sso_enforced and no provider left the
// password step is offered again, but it opens a session only for an owner, who
// turns the setting off.
func TestSSOEnforcedLostProviderSignIn(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	corp := seedProvider(t, pool, org, "Corp", true)
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	seedUser(t, pool, org, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")
	require.NoError(t, setSSO(ctx, svc, true))
	signIn := func(want []LoginMethod, why string) {
		t.Helper()
		for _, login := range []string{"alice", "bob"} {
			assert.Equal(t, want, startLogin(t, svc, login+"@example.com"), "%s: %s", why, login)
		}
		refusedPassword(t, svc, pool, "bob", why)
		ctx, _ = loginCtx(t, svc, "alice")
	}

	signIn([]LoginMethod{oidcMethod(corp, "Corp")}, "with the provider")
	_, err := pool.Exec(t.Context(), "UPDATE idp_oidc SET enabled = false")
	require.NoError(t, err)
	signIn(passwordOnly, "without one")
	require.NoError(t, setSSO(ctx, svc, false))
	assert.Equal(t, org, passwordOrg(t, svc, "bob"), "the owner turned it off")
}

// completeTOTP finishes the login of res with a code of secret.
func completeTOTP(t *testing.T, svc *Service, res LoginResult, secret string) (string, error) {
	t.Helper()
	return svc.CompleteMFA(context.Background(), res.MFAToken, MFAProof{TOTP: codeAt(t, secret, currentStep())}, "test")
}

// TestCompleteMFAPasswordSSOEnforced: the setting turned on between the
// password and the second factor refuses a member's session and spends neither
// the factor nor the token; an owner and a provider's form login go on.
func TestCompleteMFAPasswordSSOEnforced(t *testing.T) {
	for name, tc := range map[string]struct {
		role     string
		external bool
		refused  bool
	}{
		"member": {role: principal.RoleMember, refused: true}, "admin": {role: principal.RoleAdmin, refused: true},
		"owner": {role: principal.RoleOwner}, "form login": {role: principal.RoleMember, external: true},
	} {
		t.Run(name, func(t *testing.T) {
			svc, pool, p := newMFATest(t)
			_, err := pool.Exec(t.Context(), "UPDATE membership SET role = $1", tc.role)
			require.NoError(t, err)
			secret := dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, p.UserID)
			var res LoginResult
			if tc.external {
				res, err = svc.ExternalLogin(t.Context(), formRef(t, svc, p), externalIn("sub-a", "alice@example.com"), "test")
				require.NoError(t, err)
			} else {
				res = loginMFA(t, svc)
			}
			enforceSSO(t, pool, p.OrgID, true)

			token, err := completeTOTP(t, svc, res, secret)
			if !tc.refused {
				require.NoError(t, err)
				assert.True(t, liveSession(t, svc, token))
				return
			}
			require.ErrorIs(t, err, ErrSSORequired)
			require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
			assert.ErrorContains(t, err, "organization requires sso")
			assert.Empty(t, token)
			assert.Zero(t, sessionsOf(t, pool, p.UserID))
			assert.Zero(t, count(t, pool, "SELECT count(*) FROM audit_event WHERE action IN ('auth.login', 'auth.mfa.fail')"))
			enforceSSO(t, pool, p.OrgID, false)
			_, err = completeTOTP(t, svc, res, secret)
			assert.NoError(t, err, "nothing was spent")
		})
	}
}

// TestAcceptInviteExistingUserSSOEnforced: a user whose only membership is in an
// organization that enforces SSO accepts an invitation to another one with the
// password and gets a session there.
func TestAcceptInviteExistingUserSSOEnforced(t *testing.T) {
	svc, pool, q := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	dave := seedUser(t, pool, a, "dave", principal.RoleMember)
	seedUser(t, pool, b, "alice", principal.RoleOwner)
	enforceSSO(t, pool, a, true)
	refusedPassword(t, svc, pool, "dave", "only A")
	ctx, _ := loginCtx(t, svc, "alice")
	raw := invite(ctx, t, svc, q, "dave@example.com", principal.RoleMember)

	_, err := svc.AcceptInvite(t.Context(), AcceptInput{Token: raw, Password: "wrong horse battery"}, "test")
	require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	token, err := svc.AcceptInvite(t.Context(), AcceptInput{Token: raw, Password: testPassword}, "test")
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(t.Context(), token)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{dave, b}, []uuid.UUID{p.UserID, p.OrgID})
	assert.Equal(t, b, passwordOrg(t, svc, "dave"), "and signs in there")
}
