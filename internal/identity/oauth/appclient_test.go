package oauth_test

import (
	"fmt"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestAppClientLifecycle: the first Set creates the client with its default
// address and a secret, the next one changes the addresses and keeps the
// client; Delete ends it. Each change is audited.
func TestAppClientLifecycle(t *testing.T) {
	s := newAppStand(t)
	ctx := admin(t, s.fx)
	_, err := s.get(ctx, s.site)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no client yet")

	created, err := s.set(ctx, s.site, nil)
	require.NoError(t, err)
	c := created.GetClient()
	assert.Regexp(t, `^wapp_[a-z2-7]{26}$`, c.GetClientId())
	assert.True(t, strings.HasPrefix(created.GetClientSecret(), "wsec_") && len(created.GetClientSecret()) == 48, "wsec_ and 32 bytes in base64url")
	assert.Equal(t, []string{testAppOrigin + "/"}, c.GetRedirectUris())
	assert.Equal(t, testIssuer, c.GetIssuer())
	assert.Equal(t, testIssuer+"/.well-known/openid-configuration", c.GetDiscoveryUrl())
	assert.True(t, c.GetPkce())
	assert.NotNil(t, c.GetCreatedAt())
	assert.Nil(t, c.GetRotatedAt())

	uris := []string{testAppOrigin + "/login/generic_oauth", testAppOrigin + "/other"}
	updated, err := s.set(ctx, s.site, nil, uris...)
	require.NoError(t, err)
	assert.Empty(t, updated.GetClientSecret(), "only a new client has a secret to show")
	assert.Equal(t, c.GetClientId(), updated.GetClient().GetClientId())
	assert.Equal(t, uris, updated.GetClient().GetRedirectUris())
	got, err := s.get(ctx, s.site)
	require.NoError(t, err)
	assert.Equal(t, protojson.Format(updated.GetClient()), protojson.Format(got.GetClient()))
	_, err = s.rotate(ctx, s.site)
	require.NoError(t, err)

	require.NoError(t, s.remove(ctx, s.site))
	_, err = s.get(ctx, s.site)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(s.remove(ctx, s.site)), "a second delete")
	_, err = s.rotate(ctx, s.site)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no client to rotate")

	actions, data := s.auditOf(t, s.site)
	assert.Equal(t, []string{"idp.client.create", "idp.client.update", "idp.client.rotate_secret", "idp.client.delete"}, actions)
	id, res := c.GetClientId(), s.site.String()
	assert.Equal(t, []map[string]any{
		{"client_id": id, "resource_id": res, "pkce": true, "redirect_uris": []any{testAppOrigin + "/"}},
		{"client_id": id, "resource_id": res, "pkce": true, "redirect_uris": []any{uris[0], uris[1]}},
		{"client_id": id, "resource_id": res},
		{"client_id": id, "resource_id": res},
	}, data)
}

// TestSetAppClientValidation: a redirect URI is a plain address on the
// application's own origin, at most ten and none twice; a refusal stores
// nothing. What is not an application, or has no address, is refused as the
// lookup says.
func TestSetAppClientValidation(t *testing.T) {
	s := newAppStand(t)
	ctx := admin(t, s.fx)
	ten := make([]string, oauth.MaxRedirectURIs)
	for i := range ten {
		ten[i] = fmt.Sprintf("%s/cb%d", testAppOrigin, i)
	}
	long := testAppOrigin + "/" + strings.Repeat("a", 2048-len(testAppOrigin)-1)
	mustStart := "redirect_uri must start with " + testAppOrigin + "/"
	reserved := "redirect_uri must not be under /.werbot"
	for name, c := range map[string]struct {
		uris []string
		msg  string
	}{
		"other scheme":      {[]string{"http://grafana.apps.example.test/"}, mustStart},
		"other host":        {[]string{"https://other.apps.example.test/"}, mustStart},
		"longer host":       {[]string{testAppOrigin + ".other.example.test/"}, mustStart},
		"other port":        {[]string{testAppOrigin + ":8443/"}, mustStart},
		"userinfo":          {[]string{"https://user@grafana.apps.example.test/"}, mustStart},
		"origin as user":    {[]string{testAppOrigin + "@other.example.test/"}, mustStart},
		"no path":           {[]string{testAppOrigin}, mustStart},
		"relative":          {[]string{"/login"}, mustStart},
		"empty":             {[]string{""}, mustStart},
		"second one is bad": {[]string{ten[0], "https://other.apps.example.test/"}, mustStart},
		"query":             {[]string{testAppOrigin + "/?q=1"}, "without a query or fragment"},
		"empty query":       {[]string{testAppOrigin + "/?"}, "without a query or fragment"},
		"fragment":          {[]string{testAppOrigin + "/#f"}, "without a query or fragment"},
		"empty fragment":    {[]string{testAppOrigin + "/#"}, "without a query or fragment"},
		"not encoded":       {[]string{testAppOrigin + "/a b"}, "without a query or fragment"},
		"not a URL":         {[]string{testAppOrigin + "/%zz"}, "without a query or fragment"},
		"gateway path":      {[]string{testAppOrigin + "/.werbot"}, reserved},
		"below it":          {[]string{testAppOrigin + "/.werbot/callback"}, reserved},
		"cleaned into it":   {[]string{testAppOrigin + "/a/..//.werbot/"}, reserved},
		"encoded":           {[]string{testAppOrigin + "/%2ewerbot/callback"}, reserved},
		"too long":          {[]string{long + "a"}, "at most 2048 bytes"},
		"eleven":            {append([]string{testAppOrigin + "/one-more"}, ten...), "at most 10 redirect_uris"},
		"twice":             {[]string{ten[0], ten[1], ten[0]}, "redirect_uri is listed twice"},
	} {
		_, err := s.set(ctx, s.site, nil, c.uris...)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
		assert.ErrorContains(t, err, c.msg, name)
	}
	assert.Empty(t, s.clientRow(t, s.site), "a refusal stores nothing")

	res, err := s.set(ctx, s.site, nil, ten...)
	require.NoError(t, err, "positive control: ten")
	assert.Equal(t, ten, res.GetClient().GetRedirectUris())
	before := s.clientRow(t, s.site)
	_, err = s.set(ctx, s.site, new(false), "https://other.apps.example.test/")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, before, s.clientRow(t, s.site), "a refused update changes nothing")
	_, err = s.set(ctx, s.site, nil, long)
	require.NoError(t, err, "positive control: 2048 bytes")
	_, err = s.set(ctx, s.site, nil, testAppOrigin+"/.werbot-app/callback", testAppOrigin+"/a/.werbot")
	require.NoError(t, err, "positive control: paths the gateway hands to the application")

	for _, text := range []string{"resource is not an application", "apps domain is not configured"} {
		id := s.addApp(t, s.fx, oauth.App{}, fmt.Errorf("%s: %w", text, apperr.ErrFailedPrecondition))
		_, err := s.set(ctx, id, nil)
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), text)
		assert.ErrorContains(t, err, text)
		assert.Empty(t, s.clientRow(t, id))
	}
}

// TestSetOIDCClientRequestRules: the API refuses the same limits before the
// handler runs.
func TestSetOIDCClientRequestRules(t *testing.T) {
	req := func(uris ...string) *werbotv1.SetOIDCClientRequest {
		return &werbotv1.SetOIDCClientRequest{ResourceId: uuid.NewString(), RedirectUris: uris}
	}
	assert.NoError(t, protovalidate.Validate(req()))
	assert.NoError(t, protovalidate.Validate(req("a", strings.Repeat("a", 2048))))
	assert.Error(t, protovalidate.Validate(req("a", "a")))
	assert.Error(t, protovalidate.Validate(req("")))
	assert.Error(t, protovalidate.Validate(req(strings.Repeat("a", 2049))))
	assert.Error(t, protovalidate.Validate(req(strings.Split("a b c d e f g h i j k", " ")...)))
	assert.Error(t, protovalidate.Validate(&werbotv1.SetOIDCClientRequest{ResourceId: "x"}))
}

// TestAppClientRoles: owners and admins manage clients; a member, an agent
// of an owner and nobody do not, and change nothing.
func TestAppClientRoles(t *testing.T) {
	s := newAppStand(t)
	owner := s.fx.Principal(s.fx.OwnerID)
	_, err := s.set(principal.With(t.Context(), owner), s.site, nil)
	require.NoError(t, err, "positive control: owner")
	_, err = s.get(admin(t, s.fx), s.site)
	require.NoError(t, err, "positive control: admin")
	before := s.clientRow(t, s.site)

	agent := owner
	agent.AgentID, agent.RunID = new(uuid.New()), new(uuid.New())
	for name, c := range map[string]struct {
		as   *principal.Principal
		code connect.Code
	}{
		"member":  {new(s.fx.Principal(s.fx.MemberID)), connect.CodePermissionDenied},
		"agent":   {&agent, connect.CodePermissionDenied},
		"nobody":  {nil, connect.CodeUnauthenticated},
		"no role": {&principal.Principal{UserID: s.fx.OwnerID, OrgID: s.fx.OrgID}, connect.CodePermissionDenied},
	} {
		ctx := t.Context()
		if c.as != nil {
			ctx = principal.With(ctx, *c.as)
		}
		_, err := s.get(ctx, s.site)
		assert.Equal(t, c.code, connect.CodeOf(err), "%s: get", name)
		_, err = s.set(ctx, s.site, new(false))
		assert.Equal(t, c.code, connect.CodeOf(err), "%s: set", name)
		_, err = s.rotate(ctx, s.site)
		assert.Equal(t, c.code, connect.CodeOf(err), "%s: rotate", name)
		assert.Equal(t, c.code, connect.CodeOf(s.remove(ctx, s.site)), "%s: delete", name)
	}
	assert.Equal(t, before, s.clientRow(t, s.site))
}

// TestAppClientCrossOrg: a resource of another organization is NotFound for
// every method and its client does not change, even when the application
// lookup lets it pass.
func TestAppClientCrossOrg(t *testing.T) {
	s := newAppStand(t)
	other := dbtest.Seed(t, s.pool)
	app := oauth.App{Origin: "https://b.apps.example.test", RedirectPath: "/", PKCE: true}
	taken, bare := s.addApp(t, other, app, nil), s.addApp(t, other, app, nil)
	_, err := s.set(admin(t, other), taken, nil)
	require.NoError(t, err, "positive control: its own admin")
	before := s.clientRow(t, taken)

	ctx := admin(t, s.fx)
	for _, s.apps.trusting = range []bool{false, true} {
		for _, id := range []uuid.UUID{taken, bare} {
			_, err := s.get(ctx, id)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "get")
			_, err = s.set(ctx, id, new(false))
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "set")
			_, err = s.rotate(ctx, id)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "rotate")
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(s.remove(ctx, id)), "delete")
		}
	}
	assert.Equal(t, before, s.clientRow(t, taken))
	assert.Empty(t, s.clientRow(t, bare))
}

// TestSetOIDCClientPKCEAudit: PKCE comes from the application's default on
// create, stays on an update that does not name it, and a change is audited.
func TestSetOIDCClientPKCEAudit(t *testing.T) {
	s := newAppStand(t)
	ctx := admin(t, s.fx)
	pkce := func(id uuid.UUID, want *bool) bool {
		t.Helper()
		res, err := s.set(ctx, id, want)
		require.NoError(t, err)
		got, err := s.get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, res.GetClient().GetPkce(), got.GetClient().GetPkce())
		return got.GetClient().GetPkce()
	}
	assert.True(t, pkce(s.site, nil), "the default")
	assert.False(t, pkce(s.site, new(false)), "switched off")
	assert.False(t, pkce(s.site, nil), "an update without pkce keeps it")
	assert.True(t, pkce(s.site, new(true)), "switched on again")
	var logged []any
	actions, data := s.auditOf(t, s.site)
	for _, d := range data {
		logged = append(logged, d["pkce"])
	}
	assert.Equal(t, []string{"idp.client.create", "idp.client.update", "idp.client.update", "idp.client.update"}, actions)
	assert.Equal(t, []any{true, false, false, true}, logged)

	_, err := s.set(ctx, s.site, nil, testAppOrigin+"/custom")
	require.NoError(t, err)
	reset, err := s.set(ctx, s.site, new(false))
	require.NoError(t, err)
	assert.Equal(t, []string{testAppOrigin + "/"}, reset.GetClient().GetRedirectUris(), "an update without redirect_uris goes back to the default address")

	preset := oauth.App{Origin: testAppOrigin, RedirectPath: "/", PKCE: false}
	assert.False(t, pkce(s.addApp(t, s.fx, preset, nil), nil), "the default of a preset")
	assert.True(t, pkce(s.addApp(t, s.fx, preset, nil), new(true)), "the administrator decides")
}

// TestAppClientsNotServed: without Apps there are no application clients to
// manage, and Apps needs AppKeys to seal their secrets.
func TestAppClientsNotServed(t *testing.T) {
	s := newAppStand(t)
	keys, cfg := loadKeys(t, s.app), oauth.Config{Issuer: testIssuer, WebURL: testWebURL}
	p, err := oauth.New(s.app, keys, dbUsers{s.app}, nil, cfg)
	require.NoError(t, err)
	s.h = oauth.NewAppClientHandler(p)
	_, err = s.set(admin(t, s.fx), s.site, nil)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	_, err = s.rotate(admin(t, s.fx), s.site)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	cfg.Apps = s.apps
	_, err = oauth.New(s.app, keys, dbUsers{s.app}, nil, cfg)
	assert.Error(t, err, "Apps without AppKeys")
}
