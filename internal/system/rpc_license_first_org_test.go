package system_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/system"
)

// firstOrgOwner stands in for identity.RequireFirstOrgOwner, which system
// must not import: it refuses everyone but owners of org.
func firstOrgOwner(org uuid.UUID) func(context.Context, principal.Principal) error {
	return func(_ context.Context, p principal.Principal) error {
		if p.Role != principal.RoleOwner || p.OrgID != org {
			return fmt.Errorf("not the first organization: %w", apperr.ErrPermissionDenied)
		}
		return nil
	}
}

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

// TestLicenseFirstOrganizationOwner: only owners of the installation's
// first organization set or delete the license; an owner of another
// organization reads it with can_manage false; admins and agent tokens are
// refused.
func TestLicenseFirstOrganizationOwner(t *testing.T) {
	e := newLicEnv(t) // e.f is the first organization
	second := dbtest.Seed(t, e.pool)
	first, other := e.as(e.f.OwnerID), principal.With(context.Background(), second.Principal(second.OwnerID))
	agent := e.f.Principal(e.f.OwnerID)
	run := uuid.New()
	agent.AgentID, agent.RunID = &run, &run

	_, err := e.set(first, e.token(t, nil))
	require.NoError(t, err, "positive control: the first organization's owner uploads")
	res, err := e.get(first)
	require.NoError(t, err)
	assert.True(t, res.GetCanManage(), "the first organization's owner manages the license")

	res, err = e.get(other)
	require.NoError(t, err, "an owner of another organization reads the license")
	assert.Equal(t, "lic-1", res.GetLicense().GetLicenseId())
	assert.False(t, res.GetCanManage())
	_, err = e.set(other, e.token(t, func(p *license.Payload) { p.ID = "lic-2" }))
	assertCode(t, err, connect.CodePermissionDenied, "")
	assertCode(t, e.del(other), connect.CodePermissionDenied, "")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license WHERE id = 'lic-1'"), "refused calls keep the license")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE action LIKE 'license.%' AND org_id = $1", second.OrgID))
	assert.Equal(t, "lic-1", e.lic.Current().Payload.ID)

	for name, ctx := range map[string]context.Context{"admin": e.as(e.f.AdminID), "agent": principal.With(context.Background(), agent)} {
		_, err = e.get(ctx)
		assertCode(t, err, connect.CodePermissionDenied, "")
		_, err = e.set(ctx, e.token(t, func(p *license.Payload) { p.ID = "lic-2" }))
		assertCode(t, err, connect.CodePermissionDenied, "")
		assertCode(t, e.del(ctx), connect.CodePermissionDenied, "")
		assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license WHERE id = 'lic-1'"), name+": refused calls keep the license")
	}
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action LIKE 'license.%'"), "only the control upload is audited")

	require.NoError(t, e.del(first), "the first organization's owner deletes")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM license"))
}

// TestLicenseFirstOrganizationCheckFails: when the first organization
// check fails, GetLicense fails instead of answering can_manage, and
// SetLicense stores nothing.
func TestLicenseFirstOrganizationCheckFails(t *testing.T) {
	e := newLicEnv(t)
	_, err := e.get(e.as(e.f.OwnerID))
	require.NoError(t, err, "positive control: the working check answers")

	e.h = system.NewLicenseHandler(e.lic, func(context.Context, principal.Principal) error { return errors.New("database down") })
	_, err = e.get(e.as(e.f.OwnerID))
	assertCode(t, err, connect.CodeInternal, "internal error")
	_, err = e.set(e.as(e.f.OwnerID), e.token(t, nil))
	assertCode(t, err, connect.CodeInternal, "internal error")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM license"))
}
