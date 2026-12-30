package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestSettingsSupportEmergencyAccess: only an owner changes the setting, also when an
// admin names it beside others or with the value that it has. Everything else stays
// open to an admin, and the settings of another organization stay.
func TestSettingsSupportEmergencyAccess(t *testing.T) {
	ownerSetting(t, "support_emergency_access", "allowed", "disabled", (*werbotv1.OrgSettings).GetSupportEmergencyAccess)
}

// TestSettingsMSPAccess: the same for how an MSP enters.
func TestSettingsMSPAccess(t *testing.T) {
	ownerSetting(t, "msp_access", "approval", "standing", (*werbotv1.OrgSettings).GetMspAccess)
}

// ownerSetting tests the setting of an owner, whose default is standard.
func ownerSetting(t *testing.T, setting, standard, changed string, answer func(*werbotv1.OrgSettings) string) {
	t.Helper()
	svc, pool, _ := newTestService(t)
	h, org, other := NewHandler(svc), seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	seedUser(t, pool, org, "olga", principal.RoleOwner)
	seedUser(t, pool, org, "adam", principal.RoleAdmin)
	owner, _ := loginCtx(t, svc, "olga")
	admin, _ := loginCtx(t, svc, "adam")
	update := func(ctx context.Context, value string, paths ...string) error {
		_, err := h.UpdateSettings(ctx, connect.NewRequest(&werbotv1.UpdateSettingsRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
			Settings: &werbotv1.OrgSettings{SupportEmergencyAccess: value, MspAccess: value, RequireMfa: "off", CliSessionTtl: durationpb.New(12 * time.Hour)}}))
		return err
	}
	now := func(org uuid.UUID) (stored string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(t.Context(), "SELECT "+setting+" FROM org_setting WHERE org_id = $1", org).Scan(&stored))
		return stored
	}
	events := func() int { return count(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'settings.update'") }
	// told is the value in the newest event; nil when it has none.
	told := func() (value *string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT data->>$1::text FROM audit_event
			WHERE action = 'settings.update' ORDER BY id DESC LIMIT 1`, setting).Scan(&value))
		return value
	}
	require.Equal(t, standard, now(org), "the default")

	for _, paths := range [][]string{{setting}, {"require_mfa", setting}} {
		for _, value := range []string{changed, standard} {
			assertRefused(t, update(admin, value, paths...), "owner role required: permission denied", value, paths)
		}
	}
	assert.Equal(t, standard, now(org))
	assert.Zero(t, events())
	require.NoError(t, update(admin, changed, "cli_session_ttl"), "the value without its path is not asked for")
	assert.Nil(t, told())
	assert.Equal(t, standard, now(org))

	require.NoError(t, update(owner, changed, setting))
	assert.Equal(t, changed, now(org))
	assert.Equal(t, standard, now(other))
	assert.Equal(t, 2, events())
	assert.Equal(t, new(changed), told(), "the event says what the owner chose")
	got, err := h.GetSettings(admin, connect.NewRequest(&werbotv1.GetSettingsRequest{}))
	require.NoError(t, err)
	assert.Equal(t, changed, answer(got.Msg.GetSettings()), "an admin reads it")
	require.NoError(t, update(admin, "", "require_mfa"))
	assert.Equal(t, changed, now(org), "another change keeps it")
	for _, value := range []string{"maybe", ""} {
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(update(owner, value, setting)), value)
	}
	assert.Equal(t, changed, now(org))
}

// TestGetSessionSupportAccess: the banner is what SetSupportAccess reads for the
// organization of the session, for each role; an error of it is one of the answer.
func TestGetSessionSupportAccess(t *testing.T) {
	svc, pool, _ := newTestService(t)
	h, org, other := NewHandler(svc), seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	var people []context.Context
	for _, role := range []string{principal.RoleOwner, principal.RoleAdmin, principal.RoleMember} {
		seedUser(t, pool, org, "in-"+role, role)
		ctx, _ := loginCtx(t, svc, "in-"+role)
		people = append(people, ctx)
	}
	seedUser(t, pool, other, "olaf", principal.RoleOwner)
	stranger, _ := loginCtx(t, svc, "olaf")
	banner := func(ctx context.Context) ([]*werbotv1.SupportAccessInfo, error) {
		res, err := h.GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetSupportAccess(), nil
	}
	got, err := banner(people[0])
	require.NoError(t, err)
	assert.Empty(t, got, "nothing is set")

	access := SupportBanner{RequestID: uuid.New(), ExpiresAt: time.Now().Add(time.Hour).Truncate(time.Microsecond), User: "Sam (sam)", Emergency: true}
	var failure error
	svc.SetSupportAccess(func(_ context.Context, _ pgx.Tx, id uuid.UUID) ([]SupportBanner, error) {
		if id != org {
			return nil, failure
		}
		return []SupportBanner{access}, failure
	})
	for _, ctx := range people {
		got, err = banner(ctx)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, []any{access.RequestID.String(), access.User, true}, []any{got[0].GetRequestId(), got[0].GetUser(), got[0].GetEmergency()})
		assert.True(t, access.ExpiresAt.Equal(got[0].GetExpiresAt().AsTime()))
	}
	got, err = banner(stranger)
	require.NoError(t, err)
	assert.Empty(t, got)
	failure = errors.New("no database")
	_, err = banner(people[2])
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

// TestEndSupportAccessWithoutFactor: who must enroll a second factor first can end the
// own support access, and do nothing else with support.
func TestEndSupportAccessWithoutFactor(t *testing.T) {
	ctx := stateCtx(principal.RoleMember, "all", false, -1)
	for _, procedure := range []string{werbotv1connect.SupportAccessServiceRequestAccessProcedure, werbotv1connect.SupportAccessServiceListRequestsProcedure,
		werbotv1connect.SupportAccessServiceGetRequestProcedure, werbotv1connect.SupportAccessServiceApproveRequestProcedure,
		werbotv1connect.SupportAccessServiceDenyRequestProcedure, werbotv1connect.SupportAccessServiceRevokeAccessProcedure} {
		assertRefused(t, throughFresh(ctx, procedure, &werbotv1.EndAccessRequest{}), "mfa enrollment required", procedure)
	}
	require.NoError(t, throughFresh(ctx, werbotv1connect.SupportAccessServiceEndAccessProcedure, &werbotv1.EndAccessRequest{}))
	require.NoError(t, throughFresh(ctx, werbotv1connect.ProfileServiceGetProfileProcedure, &werbotv1.GetProfileRequest{}), "control")
}
