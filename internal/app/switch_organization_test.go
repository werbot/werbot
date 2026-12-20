package app

import (
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestOpenCreatedOrganization: a user opens the organization they created and
// returns, in one browser. A request of another site does not switch.
func TestOpenCreatedOrganization(t *testing.T) {
	_, url := dbtest.New(t)
	r := startLicensed(t, url)
	owner, ctx := ownerOf(t, r.api), t.Context()
	auth := werbotv1connect.NewAuthServiceClient(owner, r.api)
	current := func() (id, role string) {
		t.Helper()
		res, err := auth.GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
		require.NoError(t, err)
		return res.Msg.GetOrganization().GetId(), res.Msg.GetRole().String()
	}
	open := func(id string, headers map[string]string) error {
		req := connect.NewRequest(&werbotv1.SwitchOrganizationRequest{OrgId: id})
		for k, v := range headers {
			req.Header().Set(k, v)
		}
		_, err := auth.SwitchOrganization(ctx, req)
		return err
	}
	first, _ := current()
	made, err := werbotv1connect.NewOrganizationServiceClient(owner, r.api).CreateOrganization(ctx,
		connect.NewRequest(&werbotv1.CreateOrganizationRequest{Name: "Second"}))
	require.NoError(t, err)
	second := made.Msg.GetOrganization().GetId()
	mine, err := auth.ListMyOrganizations(ctx, connect.NewRequest(&werbotv1.ListMyOrganizationsRequest{}))
	require.NoError(t, err)
	names := map[string]string{}
	for _, o := range mine.Msg.GetOrganizations() {
		names[o.GetId()] = o.GetName()
	}
	require.Equal(t, map[string]string{first: "Acme", second: "Second"}, names)

	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(open(second, crossSite)))
	id, _ := current()
	assert.Equal(t, first, id)
	for _, org := range []string{second, first} {
		require.NoError(t, open(org, map[string]string{"Sec-Fetch-Site": "same-origin"}))
		id, role := current()
		assert.Equal(t, [2]string{org, "ROLE_OWNER"}, [2]string{id, role})
	}
}

// TestCanCreateOrganizationAgrees: can_create_organization says what
// CreateOrganization does, for every setting, user and kind of session.
func TestCanCreateOrganizationAgrees(t *testing.T) {
	pool, url := dbtest.New(t)
	r := startLicensed(t, url)
	owner, ctx, sys := ownerOf(t, r.api), t.Context(), dbtest.SystemPool(t, pool)
	auth, orgs := werbotv1connect.NewAuthServiceClient(owner, r.api), werbotv1connect.NewOrganizationServiceClient(owner, r.api)
	answers := map[bool]int{}
	for _, creation := range []string{"admins", "users"} {
		for _, admin := range []bool{true, false} {
			for _, bound := range []bool{false, true} {
				name := fmt.Sprintf("%s, instance admin %t, bound %t", creation, admin, bound)
				_, err := sys.Exec(ctx, `WITH i AS (UPDATE installation SET org_creation = $1), u AS (UPDATE users SET instance_admin = $2)
					UPDATE user_session SET idp_bound = $3`, creation, admin, bound)
				require.NoError(t, err)
				res, err := auth.ListMyOrganizations(ctx, connect.NewRequest(&werbotv1.ListMyOrganizationsRequest{}))
				require.NoError(t, err)
				can := res.Msg.GetCanCreateOrganization()
				answers[can]++
				_, err = orgs.CreateOrganization(ctx, connect.NewRequest(&werbotv1.CreateOrganizationRequest{Name: name}))
				if can {
					assert.NoError(t, err, name)
				} else {
					assert.Error(t, err, name)
				}
			}
		}
	}
	assert.Equal(t, map[bool]int{true: 3, false: 5}, answers)
}
