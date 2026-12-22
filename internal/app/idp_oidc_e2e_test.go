package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A person signs in to an application through Werbot, with the application
// behind the gateway as in production. The application gets an ID token that
// the published keys verify, with the person, their organization and the role
// of the preset in groups, and userinfo that says the same. A person without
// access gets access_denied, and a disabled member gets nothing, at any step.
func TestOIDCAppLoginE2E(t *testing.T) {
	a := startApps(t)
	ops, _ := a.opsTeam(t)
	app := a.startOIDCApp(t, &sitev1.RoleRule{TeamId: ops, Role: "role:admin"})
	alice := a.browser(t, 0, a.web.Jar)
	require.Equal(t, http.StatusOK, a.login(t, alice, oidcHost).StatusCode, "the application is open through the gateway")

	got := app.signIn(t, alice)
	claims := verifyAssertion(t, a.url, got.idToken)
	about := map[string]any{"sub": a.alice, "email": "alice@example.com", "name": ownerSetup.GetName(),
		"groups": []any{"role:admin"}, "org_id": a.orgID(t).String()}
	assert.Equal(t, about, got.userinfo)
	for name, want := range about {
		assert.Equal(t, want, claims[name], name)
	}
	assert.Equal(t, a.url, claims["iss"])
	assert.Equal(t, []any{app.clientID}, claims["aud"])
	assert.Equal(t, "n-e2e", claims["nonce"])
	assert.InDelta(t, 300, claims["exp"].(float64)-claims["iat"].(float64), 1)
	assert.True(t, got.refreshToken == "", "no refresh token")
	const logins = `SELECT count(*) FROM audit_event WHERE action = 'idp.oidc.login' AND target_id = $1 AND actor_user_id = $2`
	assert.Equal(t, 1, a.count(t, logins, app.id.String(), a.alice))

	_, _, id := a.addMember(t, "bob")
	dbtest.Team(t, a.pool, a.orgID(t), id)
	bob := app.around(t, "bob")
	u, err := app.approve(t, bob, app.begin(t, bob))
	require.NoError(t, err)
	assert.Equal(t, oidcHost+"/auth/callback", u.Host+u.Path)
	assert.False(t, u.Query().Has("code"), "a person without access gets no code")
	assert.Equal(t, a.url, u.Query().Get("iss"))
	assert.Equal(t, appLogin{refused: "access_denied"}, app.land(t, bob, u.String(), nil))
	assert.Zero(t, a.count(t, logins, app.id.String(), id.String()))

	_, err = a.api.acc.CreateBinding(context.Background(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: id.String(), ResourceId: app.id.String()}))
	require.NoError(t, err)
	got = app.signIn(t, bob)
	assert.Equal(t, []any{}, got.userinfo["groups"], "no rule names bob's team: neither a role nor the team")
	require.NoError(t, app.userinfoRefused(got), "positive control")

	pending, callback := app.begin(t, bob), app.callback(t, bob)
	_, err = a.pool.Exec(context.Background(), "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", id)
	require.NoError(t, err)
	assert.Error(t, app.userinfoRefused(got), "a token from before")
	assert.Contains(t, app.land(t, bob, callback, nil).refused, "invalid_grant", "a code from before")
	_, err = app.approve(t, bob, pending)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a login begun before: %v", err)
}

// The tokens of an application open nothing else, its code works once, a
// rotated secret ends the old one at once, and the id of a login is not
// enough to collect its code.
func TestOIDCAppTokensE2E(t *testing.T) {
	a := startApps(t)
	remote := a.startRemoteReplica(t) // the replica an MCP client can sign in to
	a.url = remote.url
	app := a.startOIDCApp(t)
	alice := app.around(t, "alice")
	got := app.signIn(t, alice)

	resources := func(token string) error {
		_, err := werbotv1connect.NewResourceServiceClient(&http.Client{Transport: bearerTransport(token)}, a.url).
			ListResources(context.Background(), connect.NewRequest(&werbotv1.ListResourcesRequest{}))
		return err
	}
	mcpStatus := func(token string) int {
		status, _ := mcpPost(t, &http.Client{Transport: bearerTransport(token)}, a.url)
		return status
	}
	_, cli := a.cliLogin(t, false)
	require.NoError(t, resources(cli.AccessToken), "positive control: a CLI token")
	mcpToken, _ := remote.connect(t).accessToken(t)
	require.Equal(t, http.StatusOK, mcpStatus(mcpToken), "positive control: an MCP token")
	for name, token := range map[string]string{"access token": got.accessToken, "ID token": got.idToken} {
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(resources(token)), "the API and the %s", name)
		assert.Equal(t, http.StatusUnauthorized, mcpStatus(token), "MCP and the %s", name)
	}

	callback := app.callback(t, alice)
	cookies := app.cookies(alice)
	require.Empty(t, app.land(t, alice, callback, nil).refused, "positive control: the first use")
	assert.Contains(t, app.land(t, alice, callback, cookies).refused, "invalid_grant", "the second use")

	callback = app.callback(t, alice)
	secret := app.rotate(t)
	assert.Contains(t, app.land(t, alice, callback, nil).refused, "invalid_client", "the old secret")
	app.configure(t, secret)
	app.signIn(t, alice)

	u, err := app.approve(t, alice, app.begin(t, alice))
	require.NoError(t, err)
	q := u.Query()
	q.Del("proof")
	bare := *u
	bare.RawQuery = q.Encode()
	res := do(t, alice, http.MethodGet, bare.String(), nil)
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
	assert.Empty(t, res.Header.Get("Location"))
	assert.Empty(t, app.land(t, alice, location(t, alice, u.String()).String(), nil).refused, "with the proof the login goes on")
}

// Secrets, codes, tokens and proofs of finished and refused logins are in no
// log of the server or the gateway, no audit event and no query log.
func TestIdPSecretsNotLogged(t *testing.T) {
	a := startApps(t)
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	a.logged(t, logs)
	app := a.startOIDCApp(t)
	alice := a.browser(t, 0, a.web.Jar)
	require.Equal(t, http.StatusOK, a.login(t, alice, oidcHost).StatusCode)

	hidden := []string{oauth.AppSecretPrefix}
	callback := func() string { // app.callback, keeping the proof and the code
		u, err := app.approve(t, alice, app.begin(t, alice))
		require.NoError(t, err)
		back := location(t, alice, u.String())
		for _, v := range []string{u.Query().Get("proof"), back.Query().Get("code")} {
			require.True(t, v != "")
			hidden = append(hidden, v, url.QueryEscape(v))
		}
		return back.String()
	}
	got := app.land(t, alice, callback(), nil)
	require.Empty(t, got.refused)
	hidden = append(hidden, got.accessToken, got.idToken)
	next := callback()
	app.rotate(t)
	require.Contains(t, app.land(t, alice, next, nil).refused, "invalid_client")
	_, err := a.pool.Exec(context.Background(), "UPDATE oidc_app_client SET redirect_uris = '{https://argo.apps.test/other}'")
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, do(t, alice, http.MethodGet, location(t, alice, "https://"+oidcHost+"/login").String(), nil).StatusCode)

	sid := a.lastSession(t, httpsfront.Name, app.id)
	require.NoError(t, a.terminate(t, sid, "done"))
	lineOf(t, a.querylog(t, a.web, sid, hidden...), "GET /auth/callback")
	var audit string
	require.NoError(t, a.pool.QueryRow(context.Background(), "SELECT string_agg(e::text, ' ') FROM audit_event e").Scan(&audit))
	for _, action := range []string{"idp.client.create", "idp.client.rotate_secret", "idp.oidc.login"} {
		require.True(t, strings.Contains(audit, action), action)
	}
	log := logs.String()
	require.True(t, strings.Contains(log, "oauth: application client refused"), "the log has the authorization server")
	require.True(t, strings.Contains(log, "gateway: serving"), "and the gateway")
	for name, text := range map[string]string{"log": log, "audit": audit} {
		for i, h := range hidden {
			assert.False(t, strings.Contains(text, h), "the %s carries hidden value %d", name, i)
		}
	}
}
