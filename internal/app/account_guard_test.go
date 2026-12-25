package app

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestBoundSessionRefusals: the server refuses a change of the shared account
// to a session bound to its organization, before it asks for a second factor,
// and the rights of an instance admin; the same session has both while it is
// not bound.
func TestBoundSessionRefusals(t *testing.T) {
	pool, url := dbtest.New(t)
	r := startLicensed(t, url)
	owner, ctx, sys := ownerOf(t, r.api), t.Context(), dbtest.SystemPool(t, pool)
	mfa := werbotv1connect.NewMFAServiceClient(owner, r.api)
	orgs := werbotv1connect.NewOrganizationServiceClient(owner, r.api)
	inst := werbotv1connect.NewInstanceServiceClient(owner, r.api)
	enroll := func() error {
		_, err := mfa.EnrollTOTP(ctx, connect.NewRequest(&werbotv1.EnrollTOTPRequest{}))
		return err
	}
	_, err := orgs.CreateOrganization(ctx, connect.NewRequest(&werbotv1.CreateOrganizationRequest{Name: "Second"}))
	require.NoError(t, err)
	require.NoError(t, enroll(), "control: the first factor")
	_, err = inst.ListOrganizations(ctx, connect.NewRequest(&werbotv1.ListOrganizationsRequest{}))
	require.NoError(t, err, "control: the instance admin")
	_, err = inst.ListInstanceAdmins(ctx, connect.NewRequest(&werbotv1.ListInstanceAdminsRequest{}))
	require.NoError(t, err, "control: the instance admin")
	_, err = sys.Exec(ctx, "UPDATE totp_secret SET confirmed_at = now()")
	require.NoError(t, err)
	err = enroll()
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "control: a fresh factor is asked for")

	tag, err := sys.Exec(ctx, "UPDATE user_session SET idp_bound = true")
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	err = enroll()
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.ErrorContains(t, err, "this sign-in cannot change an account shared with another organization")
	_, err = inst.ListOrganizations(ctx, connect.NewRequest(&werbotv1.ListOrganizationsRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.ErrorContains(t, err, "instance admin required")
	_, err = inst.ListInstanceAdmins(ctx, connect.NewRequest(&werbotv1.ListInstanceAdminsRequest{}))
	assert.ErrorContains(t, err, "instance admin required")
	_, err = sys.Exec(ctx, "UPDATE user_session SET mfa_at = now()")
	require.NoError(t, err)
	_, err = inst.RemoveInstanceAdmin(ctx, connect.NewRequest(&werbotv1.RemoveInstanceAdminRequest{UserId: uuid.NewString()}))
	assert.ErrorContains(t, err, "instance admin required", "with a fresh second factor too")
	_, err = sys.Exec(ctx, "UPDATE user_session SET idp_bound = false")
	require.NoError(t, err)
	_, err = inst.RemoveInstanceAdmin(ctx, connect.NewRequest(&werbotv1.RemoveInstanceAdminRequest{UserId: uuid.NewString()}))
	assert.ErrorContains(t, err, "instance admin not found", "control: the same call in a session that is not bound")
}
