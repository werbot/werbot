package identity

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// login signs staff in with the password and the second factor and returns the
// organization that opened. step moves the clock of the codes: each is good once.
func (s supportStand) login(t *testing.T, step int64) uuid.UUID {
	t.Helper()
	res, err := s.svc.Login(t.Context(), staffEmail, testPassword, "test")
	require.NoError(t, err)
	require.NotEmpty(t, res.MFAToken)
	token, err := s.svc.CompleteMFA(t.Context(), res.MFAToken, MFAProof{TOTP: codeAt(t, s.secret, currentStep()+step)}, "test")
	require.NoError(t, err)
	return sessionOf(t, s.svc, token).OrgID
}

// TestLoginPrefersRegularMembership: a login opens the regular organization, though
// the temporary membership is older and the regular organization suspended. When the
// regular one is disabled too, it opens none.
func TestLoginPrefersRegularMembership(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	s.exec(t, "UPDATE membership SET created_at = now() - interval '2 hours' WHERE org_id = $1 AND user_id = $2", s.customer, s.staff)
	s.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", s.home)
	assert.Equal(t, s.home, s.login(t, 0))
	disable(t, s.pool, s.home, s.staff)
	s.refusedLogin(t, ErrMembershipDisabled)
}

// TestSwitchToSupportOrg: a temporary member opens the organization that demands SSO
// without its provider, but only within minutes of a second factor. For a regular
// member nothing changes.
func TestSwitchToSupportOrg(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	seedProvider(t, s.pool, s.customer, "Corp", true)
	enforceSSO(t, s.pool, s.customer, true)
	token := sessionIn(t, s.svc, s.pool, s.staff, s.home)
	mfaAt := func(ago string) {
		s.exec(t, "UPDATE user_session SET mfa_at = now() - $2::text::interval WHERE user_id = $1", s.staff, ago)
	}
	refused := func(why string) {
		t.Helper()
		_, err := s.auth().SwitchOrganization(t.Context(), cookieReq(&werbotv1.SwitchOrganizationRequest{OrgId: s.customer.String()}, token))
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), why)
		require.ErrorContains(t, err, "mfa required", why)
		assert.Equal(t, s.home, sessionOf(t, s.svc, token).OrgID, why)
	}
	refused("no second factor in the session")
	mfaAt("6 minutes")
	refused("an old one")
	s.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", s.staff)
	mfaAt("6 minutes")
	refused("an old one of a factor that is gone")
	s.exec(t, "UPDATE user_session SET mfa_at = NULL")
	refused("neither one nor a factor")

	mfaAt("1 minute")
	mine, err := s.svc.ListMyOrganizations(principal.With(t.Context(), sessionOf(t, s.svc, token)))
	require.NoError(t, err)
	require.Len(t, mine.Organizations, 2)
	assert.Empty(t, mine.Organizations[0].SSOMethods, "no provider to go to")
	opened, err := switchTo(t, s.svc, token, s.customer)
	require.NoError(t, err)
	p := sessionOf(t, s.svc, opened)
	assert.Equal(t, []uuid.UUID{s.customer, s.request}, []uuid.UUID{p.OrgID, *p.SupportRequestID})
	_, err = switchTo(t, s.svc, opened, s.home)
	require.NoError(t, err, "and back")

	bob := seedUser(t, s.pool, s.home, "bob", principal.RoleMember)
	join(t, s.pool, s.customer, bob, principal.RoleAdmin)
	browser := sessionIn(t, s.svc, s.pool, bob, s.home)
	_, err = switchTo(t, s.svc, browser, s.customer)
	require.ErrorIs(t, err, ErrSSORequired, "a regular member")
	enforceSSO(t, s.pool, s.customer, false)
	_, err = switchTo(t, s.svc, browser, s.customer)
	require.NoError(t, err, "a regular member without a second factor")
}

// TestPasswordResetSkipsSupportOrg: a new password of staff is no event of the
// customer, also when the temporary membership is the older one or the only one.
func TestPasswordResetSkipsSupportOrg(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	s.exec(t, "UPDATE membership SET created_at = now() - interval '2 hours' WHERE org_id = $1 AND user_id = $2", s.customer, s.staff)
	orgs := func() (request, reset *uuid.UUID) {
		require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
			u, err := newStore(tx).GetResetUser(t.Context(), staffEmail)
			require.NoError(t, err)
			request = u.OrgID
			reset, err = resetOrg(t.Context(), newStore(tx), s.staff)
			return err
		}))
		return request, reset
	}
	request, reset := orgs()
	assert.Equal(t, []uuid.UUID{s.home, s.home}, []uuid.UUID{*request, *reset})
	s.exec(t, "DELETE FROM membership WHERE org_id = $1", s.home)
	request, reset = orgs()
	assert.Nil(t, request)
	assert.Nil(t, reset)
}
