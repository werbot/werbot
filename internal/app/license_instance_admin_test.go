package app

import (
	"crypto/rand"
	"net/http"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// TestUpgradedOwnerManagesInstallation: after the upgrade of an installation
// with one organization its owner is the instance admin and manages the
// license and the OAuth signing key as before. A member the owner promotes
// to owner after the upgrade is none: the license and the key refuse them.
func TestUpgradedOwnerManagesInstallation(t *testing.T) {
	d := newPhase4(t)
	lateToken := rand.Text()
	var late uuid.UUID
	require.NoError(t, d.login.QueryRow(t.Context(), `WITH u AS (INSERT INTO users (email, login, name, password_hash)
			VALUES ('late@example.test', 'late', 'Late', 'x') RETURNING id),
		m AS (INSERT INTO membership (org_id, user_id, role) SELECT $1, id, 'admin' FROM u),
		k AS (INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
			SELECT sha256($2::text::bytea), id, $1, now() + interval '1 day' FROM u)
		SELECT id FROM u`, d.org, lateToken).Scan(&late))
	r := startLicensed(t, d.url)
	client := func(token string) *http.Client {
		return &http.Client{Transport: headerTransport{"Cookie", "werbot_session=" + token}}
	}
	ctx, owner, promoted := t.Context(), client(d.token), client(lateToken)
	instanceAdmin := func(hc *http.Client) bool {
		t.Helper()
		me, err := werbotv1connect.NewAuthServiceClient(hc, r.api).GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
		require.NoError(t, err)
		require.Equal(t, werbotv1.Role_ROLE_OWNER, me.Msg.GetRole())
		return me.Msg.GetInstanceAdmin()
	}
	seesOAuthKey := func(hc *http.Client) bool {
		t.Helper()
		res, err := werbotv1connect.NewCAServiceClient(hc, r.api).ListCAs(ctx, connect.NewRequest(&werbotv1.ListCAsRequest{}))
		require.NoError(t, err)
		return slices.ContainsFunc(res.Msg.GetCas(), func(ca *werbotv1.OrgCA) bool { return ca.GetPurpose() == "oauth" })
	}
	_, err := werbotv1connect.NewMemberServiceClient(owner, r.api).UpdateMemberRole(ctx,
		connect.NewRequest(&werbotv1.UpdateMemberRoleRequest{UserId: late.String(), Role: werbotv1.Role_ROLE_OWNER}))
	require.NoError(t, err)
	token := signLicense(t, d.login, []string{"saml"}, time.Now().AddDate(1, 0, 0))

	assert.True(t, instanceAdmin(owner))
	assert.True(t, seesOAuthKey(owner))
	lic := werbotv1connect.NewLicenseServiceClient(owner, r.api)
	_, err = lic.SetLicense(ctx, connect.NewRequest(&werbotv1.SetLicenseRequest{Token: token}))
	require.NoError(t, err)
	assert.NotNil(t, features(t, owner, r.api).GetExpiresAt())

	assert.False(t, instanceAdmin(promoted))
	assert.False(t, seesOAuthKey(promoted))
	f := features(t, promoted, r.api)
	assert.Equal(t, "valid", f.GetStatus())
	assert.Nil(t, f.GetExpiresAt())
	lateLic := werbotv1connect.NewLicenseServiceClient(promoted, r.api)
	_, getErr := lateLic.GetLicense(ctx, connect.NewRequest(&werbotv1.GetLicenseRequest{}))
	_, setErr := lateLic.SetLicense(ctx, connect.NewRequest(&werbotv1.SetLicenseRequest{Token: token}))
	_, delErr := lateLic.DeleteLicense(ctx, connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	for name, err := range map[string]error{"GetLicense": getErr, "SetLicense": setErr, "DeleteLicense": delErr} {
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), name)
		assert.ErrorContains(t, err, "instance admin required", name)
	}

	got, err := lic.GetLicense(ctx, connect.NewRequest(&werbotv1.GetLicenseRequest{}))
	require.NoError(t, err)
	assert.NotEmpty(t, got.Msg.GetLicense().GetLicenseId(), "refused calls keep the license")
	assert.True(t, got.Msg.GetCanManage())
	_, err = lic.DeleteLicense(ctx, connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	require.NoError(t, err)
}
