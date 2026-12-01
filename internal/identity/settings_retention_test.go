package identity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// storedRetention reports whether org_setting.recording_retention is NULL and,
// if not, whether it equals want.
func storedRetention(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, want string) (isNull, equal bool) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT recording_retention IS NULL, coalesce(recording_retention = $2::interval, false) FROM org_setting WHERE org_id = $1",
		org, want).Scan(&isNull, &equal))
	return isNull, equal
}

func TestSettingsRecordingRetention(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "owner", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "owner")
	p, _ := principal.Require(ctx)
	paths := []string{"recording_retention"}

	got, err := svc.Settings(context.Background(), org)
	require.NoError(t, err)
	assert.Zero(t, got.RecordingRetention, "NULL by default: keep forever")

	got, err = svc.UpdateSettings(ctx, p, OrgSettings{RecordingRetention: 720 * time.Hour, CLISessionTTL: time.Minute}, paths)
	require.NoError(t, err)
	want := defaultSettings
	want.RecordingRetention = 720 * time.Hour
	assert.Equal(t, want, got, "only recording_retention changes")
	isNull, equal := storedRetention(t, pool, org, "30 days")
	assert.False(t, isNull)
	assert.True(t, equal, "stored as 30 days")
	stored, err := svc.Settings(context.Background(), org)
	require.NoError(t, err)
	assert.Equal(t, want, stored)

	for name, d := range map[string]time.Duration{"12h": 12 * time.Hour, "just below 24h": 24*time.Hour - time.Second, "negative": -time.Hour} {
		_, err = svc.UpdateSettings(ctx, p, OrgSettings{RecordingRetention: d}, paths)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.ErrorContains(t, err, "recording_retention must be empty or at least 24h", name)
	}
	stored, err = svc.Settings(context.Background(), org)
	require.NoError(t, err)
	assert.Equal(t, want, stored, "failed updates change nothing")

	got, err = svc.UpdateSettings(ctx, p, OrgSettings{RecordingRetention: 24 * time.Hour}, paths)
	require.NoError(t, err)
	assert.Equal(t, 24*time.Hour, got.RecordingRetention, "24h is the lower bound")

	got, err = svc.UpdateSettings(ctx, p, OrgSettings{}, paths)
	require.NoError(t, err)
	assert.Equal(t, defaultSettings, got)
	isNull, _ = storedRetention(t, pool, org, "0")
	assert.True(t, isNull, "0 stores NULL")

	var fields []any
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT data->'fields' FROM audit_event WHERE action = 'settings.update' ORDER BY created_at DESC LIMIT 1").Scan(&fields))
	assert.Equal(t, []any{"recording_retention"}, fields)
}

// TestSettingsRecordingRetentionRPC runs behind the validation interceptor, as
// serve does: an explicit 0s passes protovalidate and stores NULL.
func TestSettingsRecordingRetentionRPC(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "owner", principal.RoleOwner)
	_, tok := loginCtx(t, svc, "owner")
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewSettingsServiceHandler(NewHandler(svc), connect.WithInterceptors(validate.NewInterceptor())))
	srv := httptest.NewServer(Middleware(svc, nil)(mux))
	t.Cleanup(srv.Close)
	client := werbotv1connect.NewSettingsServiceClient(srv.Client(), srv.URL)
	cookie := sessionCookieName(true)
	ctx := context.Background()
	update := func(d *durationpb.Duration) (*connect.Response[werbotv1.UpdateSettingsResponse], error) {
		return client.UpdateSettings(ctx, withCookie(&werbotv1.UpdateSettingsRequest{
			Settings:   &werbotv1.OrgSettings{RecordingRetention: d},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"recording_retention"}},
		}, cookie, tok))
	}

	got, err := client.GetSettings(ctx, withCookie(&werbotv1.GetSettingsRequest{}, cookie, tok))
	require.NoError(t, err)
	assert.Nil(t, got.Msg.GetSettings().GetRecordingRetention(), "unset while NULL")

	res, err := update(durationpb.New(720 * time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 720*time.Hour, res.Msg.GetSettings().GetRecordingRetention().AsDuration())
	got, err = client.GetSettings(ctx, withCookie(&werbotv1.GetSettingsRequest{}, cookie, tok))
	require.NoError(t, err)
	assert.Equal(t, 720*time.Hour, got.Msg.GetSettings().GetRecordingRetention().AsDuration())

	_, err = update(durationpb.New(12 * time.Hour))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "below 24h")
	_, err = update(durationpb.New(-time.Hour))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "negative")

	// ~300 years saturates AsDuration at MaxInt64 ns; it must read back
	// positive and keep later updates of other fields valid.
	_, err = update(&durationpb.Duration{Seconds: 300 * 365 * 24 * 3600})
	require.NoError(t, err)
	got, err = client.GetSettings(ctx, withCookie(&werbotv1.GetSettingsRequest{}, cookie, tok))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, got.Msg.GetSettings().GetRecordingRetention().AsDuration(), 24*time.Hour, "read back positive")
	_, err = client.UpdateSettings(ctx, withCookie(&werbotv1.UpdateSettingsRequest{
		Settings:   &werbotv1.OrgSettings{LockMode: "strict"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"lock_mode"}},
	}, cookie, tok))
	require.NoError(t, err, "a later update of another field still passes validation")

	res, err = update(durationpb.New(0))
	require.NoError(t, err, "explicit 0s passes protovalidate")
	assert.Nil(t, res.Msg.GetSettings().GetRecordingRetention())
	isNull, _ := storedRetention(t, pool, org, "0")
	assert.True(t, isNull, "explicit 0s stores NULL")
}
