package identity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestEmailChangeRPC: the profile answers the address that waits for its link,
// and the link is followed without a session.
func TestEmailChangeRPC(t *testing.T) {
	svc, pool, q := newTestService(t)
	alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	h := NewHandler(svc)
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewProfileServiceHandler(h))
	mux.Handle(werbotv1connect.NewAuthServiceHandler(h))
	srv := httptest.NewServer(Middleware(svc, nil)(mux))
	t.Cleanup(srv.Close)
	profile := werbotv1connect.NewProfileServiceClient(srv.Client(), srv.URL)
	auth := werbotv1connect.NewAuthServiceClient(srv.Client(), srv.URL)
	_, token := loginCtx(t, svc, "alice")
	ctx := context.Background()

	got, err := profile.GetProfile(ctx, cookieReq(&werbotv1.GetProfileRequest{}, token))
	require.NoError(t, err)
	assert.Empty(t, got.Msg.GetPendingEmail())
	up, err := profile.UpdateProfile(ctx, cookieReq(&werbotv1.UpdateProfileRequest{
		Name: "alice", Email: "New@Example.com", CurrentPassword: testPassword}, token))
	require.NoError(t, err)
	assert.Equal(t, []string{"alice@example.com", "new@example.com"}, []string{up.Msg.GetUser().GetEmail(), up.Msg.GetPendingEmail()})
	got, err = profile.GetProfile(ctx, cookieReq(&werbotv1.GetProfileRequest{}, token))
	require.NoError(t, err)
	assert.Equal(t, "new@example.com", got.Msg.GetPendingEmail())

	_, err = auth.ConfirmEmailChange(ctx, connect.NewRequest(&werbotv1.ConfirmEmailChangeRequest{Token: "unknown"}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = auth.ConfirmEmailChange(ctx, connect.NewRequest(&werbotv1.ConfirmEmailChangeRequest{Token: emailChangeToken(t, q, "new@example.com")}))
	require.NoError(t, err)
	assert.Equal(t, "new@example.com", emailOf(t, pool, alice))
}
