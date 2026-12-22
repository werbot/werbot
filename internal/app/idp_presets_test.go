package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// Served: a client made without redirect URIs for a site with a preset takes
// the path of the preset.
func TestAppRedirectDefaultFromPreset(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	resources := werbotv1connect.NewResourceServiceClient(r.web, r.base)
	plain, err := resources.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: r.siteResource(t)}))
	require.NoError(t, err)
	cfg, err := anypb.New(&sitev1.Config{Upstream: "http://upstream.example.test:8080", Preset: "argocd"})
	require.NoError(t, err)
	argo, err := resources.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: "argocd", Type: "site", GatewayId: plain.Msg.GetResource().GetGatewayId(), Config: cfg}))
	require.NoError(t, err)

	created, err := werbotv1connect.NewAppServiceClient(r.web, r.base).SetOIDCClient(ctx,
		connect.NewRequest(&werbotv1.SetOIDCClientRequest{ResourceId: argo.Msg.GetResource().GetId()}))
	require.NoError(t, err)
	assert.Equal(t, []string{"https://argocd." + testAppsDomain + "/auth/callback"}, created.Msg.GetClient().GetRedirectUris())
	assert.True(t, created.Msg.GetClient().GetPkce())
}

// The role of an oidc preset is the one group of the application. With role
// rules of which none is the user's there is no group at all, also for a team
// named like a role; without rules, and for a jwt preset, the claims are those
// of any site.
func TestAppClaimsAdapterPreset(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a := s.appOrg(t)
	mine, err := s.d.Identity.CreateTeam(a.ctx, "ops")
	require.NoError(t, err)
	require.NoError(t, s.d.Identity.AddTeamMember(a.ctx, mine.ID, a.uid))
	alike, err := s.d.Identity.CreateTeam(a.ctx, "Admin")
	require.NoError(t, err)
	require.NoError(t, s.d.Identity.AddTeamMember(a.ctx, alike.ID, a.uid))
	foreign, err := s.d.Identity.CreateTeam(a.ctx, "other")
	require.NoError(t, err)
	plain, err := s.d.Inventory.Get(a.ctx, a.org, a.site)
	require.NoError(t, err)
	claims := func(name, preset string, team uuid.UUID) map[string]any {
		t.Helper()
		cfg := &sitev1.Config{Upstream: "http://upstream.example.test:8080", Preset: preset}
		if team != uuid.Nil {
			cfg.RoleRules = []*sitev1.RoleRule{{TeamId: team.String(), Role: "Admin"}}
		}
		res, err := s.d.Inventory.Create(a.ctx, a.org, inventory.CreateInput{Name: name, Type: "site", GatewayID: plain.GatewayID, Config: cfg})
		require.NoError(t, err)
		got, err := idpApps{s.d}.Claims(a.ctx, a.org, a.uid, res.ID)
		require.NoError(t, err)
		return got
	}
	usual, err := idpApps{s.d}.Claims(a.ctx, a.org, a.uid, a.site)
	require.NoError(t, err)
	require.Equal(t, []string{"Admin", "ops"}, usual["groups"])

	got := claims("argo", "argocd", mine.ID)
	assert.Equal(t, []string{"Admin"}, got["groups"])
	assert.Equal(t, usual["email"], got["email"])
	assert.Len(t, got, len(usual), "the role takes the place of the team names and adds nothing")
	none := claims("argo-other", "argocd", foreign.ID)
	assert.Equal(t, []string{}, none["groups"], "rules, none of the user's: the team Admin gives no role")
	assert.Equal(t, usual["email"], none["email"])
	assert.Equal(t, usual, claims("argo-free", "argocd", uuid.Nil), "no role rules")
	assert.Equal(t, usual, claims("graf", "grafana", mine.ID), "the role of a jwt preset goes into the assertion only")
}

// No built-in preset switches PKCE off or maps a role to a claim of its own:
// both are pinned here.
func TestAppPKCEFromPreset(t *testing.T) {
	off, on := false, true
	assert.Equal(t, oauth.App{RedirectPath: "/", PKCE: true}, clientDefaults(presets.Preset{}))
	assert.Equal(t, oauth.App{RedirectPath: "/cb", PKCE: true}, clientDefaults(presets.Preset{OIDCRedirectPath: "/cb", PKCE: &on}))
	assert.Equal(t, oauth.App{RedirectPath: "/cb"}, clientDefaults(presets.Preset{OIDCRedirectPath: "/cb", PKCE: &off}))

	claims := map[string]any{"groups": []string{"ops"}}
	putRole(claims, "", "")
	assert.Equal(t, map[string]any{"groups": []string{"ops"}}, claims)
	putRole(claims, "role", "Admin")
	assert.Equal(t, map[string]any{"groups": []string{"ops"}, "role": "Admin"}, claims)
}

// The assertion of a site with an oidc preset has no role: its groups stay the
// user's team names.
func TestAssertionNoOIDCRole(t *testing.T) {
	s := newAppsStage(t)
	ops := dbtest.Team(t, s.pool, s.f.OrgID, s.f.MemberID)
	var name string
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT name FROM team WHERE id = $1", ops).Scan(&name))
	id, _ := s.siteSession(t, s.siteRes(t, "argo", &sitev1.Config{Upstream: "http://upstream.example.test:8080", Preset: "argocd",
		Jwt: true, JwtClaims: []string{"groups"}, RoleRules: []*sitev1.RoleRule{{TeamId: ops.String(), Role: "Admin"}}}), false)
	sec, _, err := s.refresh(s.gw(), id)
	require.NoError(t, err)
	claims := s.claims(t, sec.Value)
	assert.Equal(t, []any{name}, claims["groups"])
	assert.NotContains(t, claims, "role")
}

// Neither way of a role goes on without the teams of the user: no claims for
// the ID token, no claim in the assertion.
func TestRoleTeamsLookupFails(t *testing.T) {
	boom := errors.New("boom")
	user := identity.UserClaims{Email: "u@example.test", Groups: []string{"ops"}}
	teams := func(err error) func() ([]uuid.UUID, error) {
		return func() ([]uuid.UUID, error) { return nil, err }
	}
	got, err := oidcClaims(&sitev1.Config{Preset: "argocd"}, user, teams(nil))
	require.NoError(t, err, "positive control")
	assert.Equal(t, []string{"ops"}, got["groups"])
	got, err = oidcClaims(&sitev1.Config{Preset: "argocd"}, user, teams(boom))
	assert.ErrorIs(t, err, boom)
	assert.Nil(t, got)

	s := newStage4(t, slog.New(slog.DiscardHandler))
	a := s.appOrg(t)
	creds := tunnelCredentials{ids: s.d.Identity}
	grafana := &sitev1.Config{Preset: "grafana"}
	claims := map[string]any{}
	require.NoError(t, creds.roleClaim(a.ctx, claims, a.org, a.uid, grafana), "positive control")
	assert.Equal(t, map[string]any{"role": "Viewer"}, claims)
	gone, cancel := context.WithCancel(a.ctx)
	cancel()
	claims = map[string]any{}
	assert.ErrorIs(t, creds.roleClaim(gone, claims, a.org, a.uid, grafana), context.Canceled)
	assert.Empty(t, claims, "not even the default role of the preset")
}
