package app

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestLicenseManagedByFirstOrganization: the served LicenseService lets
// only owners of the installation's first organization set and delete the
// license; an owner of a later organization reads it with can_manage false.
func TestLicenseManagedByFirstOrganization(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	r := startLicensed(t, dbURL)
	ctx := context.Background()
	first := werbotv1connect.NewLicenseServiceClient(ownerOf(t, r.api), r.api)
	id := dbtest.User(t, pool, dbtest.Org(t, pool), principal.RoleOwner)
	_, err := sys.Exec(ctx, `UPDATE users SET email = 'later@example.com',
		password_hash = (SELECT password_hash FROM users WHERE login = $2) WHERE id = $1`, id, ownerSetup.GetLogin())
	require.NoError(t, err)
	hc, _ := jarClient(t, http.DefaultTransport)
	_, err = werbotv1connect.NewAuthServiceClient(hc, r.api).Login(ctx,
		connect.NewRequest(&werbotv1.LoginRequest{Email: "later@example.com", Password: ownerPassword}))
	require.NoError(t, err)
	later := werbotv1connect.NewLicenseServiceClient(hc, r.api)
	token := signLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))

	_, err = first.SetLicense(ctx, connect.NewRequest(&werbotv1.SetLicenseRequest{Token: token}))
	require.NoError(t, err, "positive control: the first organization's owner uploads")
	got, err := first.GetLicense(ctx, connect.NewRequest(&werbotv1.GetLicenseRequest{}))
	require.NoError(t, err)
	assert.True(t, got.Msg.GetCanManage())

	got, err = later.GetLicense(ctx, connect.NewRequest(&werbotv1.GetLicenseRequest{}))
	require.NoError(t, err, "an owner of a later organization reads the license")
	assert.NotEmpty(t, got.Msg.GetLicense().GetLicenseId())
	assert.False(t, got.Msg.GetCanManage())
	const refused = "only owners of the first organization manage the installation: permission denied"
	_, err = later.SetLicense(ctx, connect.NewRequest(&werbotv1.SetLicenseRequest{Token: token}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.ErrorContains(t, err, refused)
	_, err = later.DeleteLicense(ctx, connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.ErrorContains(t, err, refused)
	var n int
	require.NoError(t, sys.QueryRow(ctx, "SELECT count(*) FROM license").Scan(&n))
	assert.Equal(t, 1, n, "refused calls keep the license")
}
