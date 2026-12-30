package identity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// formRef is linkRef of a form login (login and password) of kind ldap.
func formRef(t *testing.T, svc *Service, p principal.Principal) IdPRef {
	t.Helper()
	ref := linkRef(sysOf(t, svc), p.OrgID, seedProvider(t, sysOf(t, svc), p.OrgID, "corp", true))
	ref.Kind, ref.Password = "ldap", true
	return ref
}

func TestExternalLoginPasswordRequiresSecondFactor(t *testing.T) {
	svc, pool, p := newMFATest(t)
	ref := formRef(t, svc, p)
	ctx := context.Background()

	res, err := svc.ExternalLogin(ctx, ref, externalIn("sub-a", "alice@example.com"), "ua")
	require.NoError(t, err)
	require.NotEmpty(t, res.Token, "control: no factor, a session")
	assert.Empty(t, res.MFAToken)

	dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, p.UserID)
	_, err = svc.GenerateRecoveryCodes(ctx, p)
	require.NoError(t, err)
	before := sessionsOf(t, pool, p.UserID)
	res, err = svc.ExternalLogin(ctx, ref, externalIn("sub-a", "alice@example.com"), "ua")
	require.NoError(t, err)
	assert.Empty(t, res.Token)
	assert.Len(t, res.MFAToken, 43)
	assert.Equal(t, []string{"totp", "recovery"}, res.Methods)
	assert.Equal(t, before, sessionsOf(t, pool, p.UserID), "no session before the second factor")
	assert.Equal(t, 1, loginAudits(t, pool), "auth.login waits for CompleteMFA")
	assert.Equal(t, 1, countRows(t, pool, `SELECT count(*) FROM one_time_token WHERE kind = 'mfa_login' AND used_at IS NULL
		AND user_id = $1 AND login_method = 'ldap' AND idp_id = $2`, p.UserID, ref.IdPID))
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM user_idp_link WHERE user_id = $1 AND subject = 'sub-a'", p.UserID),
		"the link commits with the mfa_token")
}

func TestCompleteMFAExternalAudit(t *testing.T) {
	for _, tc := range []struct {
		name, role string // role is the role the mapping gives, empty for none
	}{{"no role change", ""}, {"mapping sets admin", principal.RoleAdmin}} {
		t.Run(tc.name, func(t *testing.T) {
			svc, pool, p := newMFATest(t)
			ref, in := formRef(t, svc, p), externalIn("sub-a", "alice@example.com")
			want := map[string]any{"idp_id": ref.IdPID.String(), "method": "ldap", "mfa": "totp"}
			if tc.role != "" {
				ref.Mapping, in, want["role"] = []ClaimMapping{roleRule(tc.role)}, roleIn(in, tc.role), tc.role
			}
			secret := dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, p.UserID)
			ctx := context.Background()

			res, err := svc.ExternalLogin(ctx, ref, in, "ua")
			require.NoError(t, err)
			token, err := svc.CompleteMFA(ctx, res.MFAToken, MFAProof{TOTP: codeAt(t, secret, currentStep())}, "ua")
			require.NoError(t, err)
			got, err := svc.AuthenticateSession(ctx, token)
			require.NoError(t, err)
			assert.Equal(t, p.UserID, got.UserID)
			require.NotNil(t, got.MFAAt)
			assert.Equal(t, want, lastLoginData(t, pool))
			assert.Equal(t, 1, loginAudits(t, pool))
		})
	}
}

func TestExternalLoginRedirectSkipsSecondFactor(t *testing.T) {
	svc, pool, p := newMFATest(t)
	ref := formRef(t, svc, p)
	ref.Kind, ref.Password = "oidc", false
	dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, p.UserID)
	ctx := context.Background()

	res, err := svc.ExternalLogin(ctx, ref, externalIn("sub-a", "alice@example.com"), "ua")
	require.NoError(t, err)
	assert.Empty(t, res.MFAToken)
	got, err := svc.AuthenticateSession(ctx, res.Token)
	require.NoError(t, err)
	assert.Equal(t, p.UserID, got.UserID)
	assert.Nil(t, got.MFAAt, "an IdP redirect is no Werbot second factor")
	assert.Equal(t, map[string]any{"idp_id": ref.IdPID.String(), "method": "oidc"}, lastLoginData(t, pool))
	assert.Zero(t, countRows(t, pool, "SELECT count(*) FROM one_time_token WHERE kind = 'mfa_login'"))
}

func TestExternalLoginEnrollmentRequired(t *testing.T) {
	svc, _, p := newMFATest(t)
	ref := formRef(t, svc, p)
	setRequireMFA(t, svc, "all")

	res, err := svc.ExternalLogin(context.Background(), ref, externalIn("sub-a", "alice@example.com"), "ua")
	require.NoError(t, err)
	require.NotEmpty(t, res.Token, "no factor: a session that must enroll one")
	assert.Empty(t, res.MFAToken)
	got, err := newAuthClient(t, svc).GetSession(context.Background(),
		withCookie(&werbotv1.GetSessionRequest{}, "__Host-werbot_session", res.Token))
	require.NoError(t, err)
	assert.True(t, got.Msg.GetMfaEnrollmentRequired())
}
