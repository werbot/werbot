package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// Every method of AppService has a part of the composition behind it: a
// valid request passes validation and no method answers Unimplemented. One
// about a resource finds none, the others answer the owner.
func TestAppServiceComposed(t *testing.T) {
	r := startAgentRig(t)
	svc := werbotv1.File_werbot_v1_app_proto.Services().ByName("AppService")
	req, err := structpb.NewStruct(map[string]any{"resource_id": uuid.NewString()})
	require.NoError(t, err)
	methods := svc.Methods()
	require.Positive(t, methods.Len())
	for i := range methods.Len() {
		name := string(methods.Get(i).Name())
		c := connect.NewClient[structpb.Struct, structpb.Struct](r.web, r.base+"/"+string(svc.FullName())+"/"+name, connect.WithProtoJSON())
		_, err := c.CallUnary(context.Background(), connect.NewRequest(req))
		if methods.Get(i).Input().Fields().ByName("resource_id") == nil {
			require.NoError(t, err, name)
			continue
		}
		require.Error(t, err, "%s: no such resource", name)
		assert.NotContains(t, []connect.Code{connect.CodeUnimplemented, connect.CodeInvalidArgument}, connect.CodeOf(err), "%s: %v", name, err)
	}
}

// siteResource creates, through the served API, a site in a pool with an apps domain.
func (r *agentRig) siteResource(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	gateways := werbotv1connect.NewGatewayServiceClient(r.web, r.base)
	gw, err := gateways.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	cert, key := wildcardCert(t)
	_, err = gateways.SetAppsDomain(ctx, connect.NewRequest(&werbotv1.SetAppsDomainRequest{
		GatewayId: gw.Msg.GetGateway().GetId(), Domain: testAppsDomain, CertPem: string(cert), KeyPem: string(key)}))
	require.NoError(t, err)
	cfg, err := anypb.New(&sitev1.Config{Upstream: "http://upstream.example.test:8080"})
	require.NoError(t, err)
	res, err := werbotv1connect.NewResourceServiceClient(r.web, r.base).CreateResource(ctx, connect.NewRequest(
		&werbotv1.CreateResourceRequest{Name: "grafana", Type: "site", GatewayId: gw.Msg.GetGateway().GetId(), Config: cfg}))
	require.NoError(t, err)
	return res.Msg.GetResource().GetId()
}

// Served: the OIDC client of an application is managed through AppService.
// A change needs a fresh MFA once the owner has a factor, a read does not,
// and neither an agent's run token nor a member reaches any of it (the other
// half of oauth.TestAppClientRoles).
func TestAppClientServed(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	site := r.siteResource(t)
	run := r.runToken(t, "claude")
	enrollTOTP(t, newMFAClients(r.web, r.base))
	mfaAgo := func(d string) {
		_, err := r.pool.Exec(ctx, "UPDATE user_session SET mfa_at = now() - $1::interval", d)
		require.NoError(t, err)
	}
	apps := werbotv1connect.NewAppServiceClient(r.web, r.base)
	get := func() (*werbotv1.OIDCClient, error) {
		res, err := apps.GetOIDCClient(ctx, connect.NewRequest(&werbotv1.GetOIDCClientRequest{ResourceId: site}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetClient(), nil
	}
	set := func() (*werbotv1.SetOIDCClientResponse, error) {
		res, err := apps.SetOIDCClient(ctx, connect.NewRequest(&werbotv1.SetOIDCClientRequest{ResourceId: site}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	rotate := func() error {
		_, err := apps.RotateOIDCSecret(ctx, connect.NewRequest(&werbotv1.RotateOIDCSecretRequest{ResourceId: site}))
		return err
	}
	remove := func() error {
		_, err := apps.DeleteOIDCClient(ctx, connect.NewRequest(&werbotv1.DeleteOIDCClientRequest{ResourceId: site}))
		return err
	}

	denied := func(c werbotv1connect.AppServiceClient, text, who string) {
		t.Helper()
		_, err := c.GetOIDCClient(ctx, connect.NewRequest(&werbotv1.GetOIDCClientRequest{ResourceId: site}))
		assertDenied(t, err, text, who+": get")
		_, err = c.SetOIDCClient(ctx, connect.NewRequest(&werbotv1.SetOIDCClientRequest{ResourceId: site}))
		assertDenied(t, err, text, who+": set")
		_, err = c.RotateOIDCSecret(ctx, connect.NewRequest(&werbotv1.RotateOIDCSecretRequest{ResourceId: site}))
		assertDenied(t, err, text, who+": rotate")
		_, err = c.DeleteOIDCClient(ctx, connect.NewRequest(&werbotv1.DeleteOIDCClientRequest{ResourceId: site}))
		assertDenied(t, err, text, who+": delete")
	}
	ownerRole := func(role string) {
		_, err := r.pool.Exec(ctx, "UPDATE membership SET role = $1", role) // the rig has one user
		require.NoError(t, err)
	}

	mfaAgo("6 minutes")
	_, err := set()
	assertDenied(t, err, "mfa required", "set, 6 min after the factor")
	_, err = get()
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a read passes and nothing was created")

	mfaAgo("1 minute")
	created, err := set()
	require.NoError(t, err, "1 min after the factor")
	assert.Equal(t, []string{"https://grafana." + testAppsDomain + "/"}, created.GetClient().GetRedirectUris())
	assert.True(t, created.GetClient().GetPkce())
	assert.NotEmpty(t, created.GetClientSecret())

	mfaAgo("6 minutes")
	assertDenied(t, rotate(), "mfa required", "rotate")
	assertDenied(t, remove(), "mfa required", "delete")
	got, err := get()
	require.NoError(t, err, "the client is still there")
	assert.Nil(t, got.GetRotatedAt(), "and keeps its secret")

	mfaAgo("1 minute")
	runClient := &http.Client{Transport: headerTransport{"Authorization", "Bearer " + run}}
	denied(werbotv1connect.NewAppServiceClient(runClient, r.base), "not allowed for agent tokens", "run token")
	ownerRole("member")
	denied(apps, "permission denied", "member with a fresh factor")
	ownerRole("owner")
	kept, err := get()
	require.NoError(t, err, "the refused calls left the client")
	assert.Nil(t, kept.GetRotatedAt(), "and its secret")
	require.NoError(t, rotate())
	require.NoError(t, remove())
}

// Served: an owner without a fresh factor reads the SAML identity provider,
// at the public address of the server, but does not rotate its key; an agent's
// run token does neither.
func TestSAMLIdPServed(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	run := r.runToken(t, "claude")
	enrollTOTP(t, newMFAClients(r.web, r.base))
	mfaAgo := func(d string) {
		_, err := r.pool.Exec(ctx, "UPDATE user_session SET mfa_at = now() - $1::interval", d)
		require.NoError(t, err)
	}
	apps := werbotv1connect.NewAppServiceClient(r.web, r.base)
	get := func(c werbotv1connect.AppServiceClient) (*werbotv1.GetSAMLIdPResponse, error) {
		res, err := c.GetSAMLIdP(ctx, connect.NewRequest(&werbotv1.GetSAMLIdPRequest{}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	rotate := func(c werbotv1connect.AppServiceClient, promote string) error {
		_, err := c.RotateSAMLKey(ctx, connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{Promote: promote != "", NextCertPem: promote}))
		return err
	}

	mfaAgo("6 minutes")
	first, err := get(apps)
	require.NoError(t, err, "a read needs no fresh factor")
	var org string
	require.NoError(t, r.pool.QueryRow(ctx, "SELECT org_id::text FROM saml_idp_key").Scan(&org))
	assert.Equal(t, testPublicURL+"/saml/"+org+"/metadata", first.GetEntityId())
	assertDenied(t, rotate(apps, ""), "mfa required", "next, 6 min after the factor")

	mfaAgo("1 minute")
	require.NoError(t, rotate(apps, ""), "1 min after the factor")
	next, err := get(apps)
	require.NoError(t, err)
	require.NotEmpty(t, next.GetNextCertPem())
	runs := werbotv1connect.NewAppServiceClient(&http.Client{Transport: headerTransport{"Authorization", "Bearer " + run}}, r.base)
	_, err = get(runs)
	assertDenied(t, err, "not allowed for agent tokens", "run token: read")
	assertDenied(t, rotate(runs, next.GetNextCertPem()), "not allowed for agent tokens", "run token: rotate")
	mfaAgo("6 minutes")
	assertDenied(t, rotate(apps, next.GetNextCertPem()), "mfa required", "promote, 6 min after the factor")
	kept, err := get(apps)
	require.NoError(t, err)
	assert.Equal(t, next.GetCertPem(), kept.GetCertPem(), "the refused calls left the key")
	assert.Equal(t, next.GetNextCertPem(), kept.GetNextCertPem())
	assert.Equal(t, first.GetCertPem(), kept.GetCertPem())
}

// The adapter tells the authorization server about a site without a preset:
// its address, "/" and PKCE, and the user's email, name and team names.
func TestAppClaimsAdapter(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a := s.appOrg(t)
	for _, name := range []string{"zeta", "alpha", "other"} {
		team, err := s.d.Identity.CreateTeam(a.ctx, name)
		require.NoError(t, err)
		if name != "other" { // a team the user is not in
			require.NoError(t, s.d.Identity.AddTeamMember(a.ctx, team.ID, a.uid))
		}
	}
	var email, name string
	require.NoError(t, s.pool.QueryRow(a.ctx, "SELECT email, name FROM users WHERE id = $1", a.uid).Scan(&email, &name))
	apps := idpApps{s.d}

	app, err := apps.App(a.ctx, a.org, a.site)
	require.NoError(t, err)
	assert.Equal(t, oauth.App{Origin: "https://grafana." + testAppsDomain, RedirectPath: "/", PKCE: true}, app)

	claims, err := apps.Claims(a.ctx, a.org, a.uid, a.site)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"email": email, "name": name, "groups": []string{"alpha", "zeta"}}, claims)

	_, err = apps.Claims(a.ctx, s.appOrg(t).org, a.uid, a.site)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "not a member of that organization")
}

// The adapter refuses what has no application address, and opens an
// application to who may connect to it.
func TestAppClientAdapterRefusals(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a := s.appOrg(t)
	apps := idpApps{s.d}
	ip := netip.MustParseAddr("10.0.0.1")

	_, err := apps.App(a.ctx, a.org, a.site)
	require.NoError(t, err, "positive control")
	_, err = apps.App(a.ctx, s.appOrg(t).org, a.site)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a resource of another organization")

	echo, err := s.echo(a.ctx, t, wrapperspb.String("hello"), nil)
	require.NoError(t, err)
	_, err = apps.App(a.ctx, a.org, uuid.MustParse(echo.GetId()))
	assert.EqualError(t, err, "resource is not an application: invalid argument")

	ctx, org, _ := s.org(t, "owner")
	lone, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "wiki", Type: "site",
		Config: &sitev1.Config{Upstream: "http://wiki.example.test:8080"}})
	require.NoError(t, err)
	_, err = apps.App(ctx, org, lone.ID)
	assert.EqualError(t, err, "apps domain is not configured: failed precondition")

	assert.ErrorIs(t, apps.Access(a.ctx, a.org, a.uid, a.site, ip), apperr.ErrNotFound, "no binding")
	s.bind(a.ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: a.uid.String(), ResourceId: a.site.String()})
	assert.NoError(t, apps.Access(a.ctx, a.org, a.uid, a.site, ip))
	_, err = s.pool.Exec(a.ctx, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", a.uid)
	require.NoError(t, err)
	assert.ErrorIs(t, apps.Access(a.ctx, a.org, a.uid, a.site, ip), apperr.ErrNotFound, "a disabled member")
}
