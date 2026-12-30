package system_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/system"
)

func (e licEnv) get(ctx context.Context) (*werbotv1.GetLicenseResponse, error) {
	res, err := e.h.GetLicense(ctx, connect.NewRequest(&werbotv1.GetLicenseRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (e licEnv) del(ctx context.Context) error {
	_, err := e.h.DeleteLicense(ctx, connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	return err
}

// TestLicenseServiceRequiresInstanceAdmin: only an instance admin, whatever
// the role, reads, sets and deletes the license; owners without the flag, of
// this organization and of another one, and agent runs of an instance admin
// are refused, change nothing and leave no audit.
func TestLicenseServiceRequiresInstanceAdmin(t *testing.T) {
	const refused = "instance admin required: permission denied"
	e := newLicEnv(t)
	second := dbtest.Seed(t, e.pool)
	owner := e.f.Principal(e.f.OwnerID) // without the flag
	agent := owner
	agent.InstanceAdmin, agent.AgentID, agent.RunID = true, new(uuid.New()), new(uuid.New())
	denied := map[string]principal.Principal{"owner": owner, "other owner": second.Principal(second.OwnerID), "agent": agent}
	member := e.f.Principal(e.f.MemberID)
	member.InstanceAdmin = true
	e.setAdmin(t, e.f.MemberID, true)
	admin := principal.With(t.Context(), member)
	next := e.token(t, func(p *license.Payload) { p.ID = "lic-2" })
	refuse := func() {
		t.Helper()
		for name, p := range denied {
			ctx := principal.With(t.Context(), p)
			_, err := e.get(ctx)
			assertCode(t, err, connect.CodePermissionDenied, refused)
			_, err = e.set(ctx, next)
			assertCode(t, err, connect.CodePermissionDenied, refused)
			assertCode(t, e.del(ctx), connect.CodePermissionDenied, refused)
			assert.Zero(t, e.count(t, "SELECT count(*) FROM license WHERE id = 'lic-2'"), name)
		}
	}

	res, err := e.get(admin)
	require.NoError(t, err, "positive control: an instance admin reads")
	assert.True(t, res.GetCanManage(), "true for every admitted caller")
	refuse()
	assert.Zero(t, e.count(t, "SELECT count(*) FROM license"))
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE action LIKE 'license.%'"))

	_, err = e.set(admin, e.token(t, nil))
	require.NoError(t, err, "positive control: an instance admin uploads")
	refuse()
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license WHERE id = 'lic-1'"), "refused calls keep the license")
	assert.Equal(t, "lic-1", e.lic.Current().Payload.ID)

	require.NoError(t, e.del(admin), "positive control: an instance admin deletes")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM license"))
	for _, action := range []string{"license.set", "license.delete"} {
		assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM audit_event WHERE action = $1 AND org_id IS NULL
			AND actor_user_id = $2 AND target_id = 'lic-1'`, action, e.f.MemberID), "%s is an event of the installation", action)
	}
	assert.Equal(t, 2, e.count(t, "SELECT count(*) FROM audit_event WHERE action LIKE 'license.%'"))
}

// TestLicenseLostRight: a call that began with the right of an instance admin, which is
// gone by the time that the installation is locked, stores and deletes nothing and is no
// event; the same calls with the right get through.
func TestLicenseLostRight(t *testing.T) {
	const lost = "you are no longer an instance admin: permission denied"
	e := newLicEnv(t)
	admin := e.as(e.f.OwnerID)
	_, err := e.set(admin, e.token(t, nil))
	require.NoError(t, err, "control")
	events := e.count(t, "SELECT count(*) FROM audit_event")

	e.setAdmin(t, e.f.OwnerID, false)
	next := e.token(t, func(p *license.Payload) { p.ID = "lic-2" })
	_, err = e.set(admin, next)
	assertCode(t, err, connect.CodePermissionDenied, lost)
	assertCode(t, e.del(admin), connect.CodePermissionDenied, lost)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license WHERE id = 'lic-1'"))
	assert.Equal(t, events, e.count(t, "SELECT count(*) FROM audit_event"))
	assert.Equal(t, "lic-1", e.lic.Current().Payload.ID)

	e.setAdmin(t, e.f.OwnerID, true)
	_, err = e.set(admin, next)
	require.NoError(t, err, "control")
	require.NoError(t, e.del(admin), "control")
}

// TestGetFeaturesHidesInstanceLicenseDetails: the expiry, the limits and the
// usage of the license are for instance admins; everybody else gets the
// edition, the state and the features.
func TestGetFeaturesHidesInstanceLicenseDetails(t *testing.T) {
	e := newLicEnv(t)
	_, err := e.set(e.as(e.f.OwnerID), e.token(t, nil))
	require.NoError(t, err)
	svc := system.New(system.Config{Enterprise: true, Licenses: e.lic,
		LLMConfigured: func(context.Context, uuid.UUID) (bool, error) { return true, nil }})

	full, err := getFeatures(e.as(e.f.OwnerID), svc)
	require.NoError(t, err)
	assert.NotNil(t, full.GetExpiresAt(), "control: an instance admin")
	assert.NotNil(t, full.GetLimits(), "control: an instance admin")
	assert.NotNil(t, full.GetUsage(), "control: an instance admin")

	for name, p := range map[string]principal.Principal{"owner without the flag": e.f.Principal(e.f.OwnerID), "member": e.f.Principal(e.f.MemberID)} {
		got, err := getFeatures(principal.With(t.Context(), p), svc)
		require.NoError(t, err, name)
		assert.Nil(t, got.GetExpiresAt(), name)
		assert.Nil(t, got.GetLimits(), name)
		assert.Nil(t, got.GetUsage(), name)
		assert.Equal(t, "enterprise", got.GetEdition(), name)
		assert.Equal(t, "valid", got.GetStatus(), name)
		assert.Equal(t, []string{"saml"}, got.GetFeatures(), name)
		assert.True(t, got.GetLlmConfigured(), name)
	}
}
