package oauth_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// relyingParty is a standard OIDC client of the stand, as an application
// has it; offset moves its clock.
func (s tokenStand) relyingParty(t *testing.T, offset time.Duration) rp.RelyingParty {
	t.Helper()
	p, err := rp.NewRelyingPartyOIDC(t.Context(), s.srv.URL, s.client, s.secret, testAppRedirect, []string{"openid", "groups"},
		rp.WithSigningAlgsFromDiscovery(),
		rp.WithVerifierOpts(rp.WithIssuedAtOffset(offset), rp.WithNonce(func(context.Context) string { return "n-1" })))
	require.NoError(t, err)
	return p
}

// aboutMember is what an application learns about the member of s.
func (s tokenStand) aboutMember(t *testing.T) map[string]any {
	t.Helper()
	c, err := s.about.users.UserClaims(t.Context(), s.fx.OrgID, s.fx.MemberID)
	require.NoError(t, err)
	groups := make([]any, len(c.Groups))
	for i, g := range c.Groups {
		groups[i] = g
	}
	return map[string]any{"sub": s.fx.MemberID.String(), "email": c.Email, "name": c.Name, "groups": groups, "org_id": s.fx.OrgID.String()}
}

// TestAppLoginFlow: a standard client signs the member in: an ID token for
// it alone with the user's claims, the nonce and five minutes, whatever the
// scope. One login is audited and no CLI session opens.
func TestAppLoginFlow(t *testing.T) {
	s := newTokenStand(t)
	dbtest.Team(t, s.pool, s.fx.OrgID, s.fx.MemberID)
	want := s.aboutMember(t)
	require.Len(t, want["groups"], 1)
	call := accessCall{org: s.fx.OrgID, user: s.fx.MemberID, resource: s.site}
	for _, scope := range []string{"openid", "openid email profile groups"} {
		code, verifier, _ := s.code(t, url.Values{"scope": {scope}})
		tokens, err := rp.CodeExchange[*oidc.IDTokenClaims](t.Context(), code, s.relyingParty(t, 0), rp.WithCodeVerifier(verifier))
		require.NoError(t, err)
		got := jwtPayload(t, tokens.IDToken)
		assert.InDelta(t, 300, got["exp"].(float64)-got["iat"].(float64), 1)
		for _, k := range []string{"exp", "iat", "at_hash", "c_hash"} {
			assert.Contains(t, got, k)
			delete(got, k)
		}
		all := map[string]any{"iss": s.srv.URL, "aud": []any{s.client}, "azp": s.client, "client_id": s.client, "nonce": "n-1"}
		maps.Copy(all, want)
		assert.Equal(t, all, got, scope)
		assert.InDelta(t, 300, time.Until(tokens.Expiry).Seconds(), 5)
	}
	assert.Equal(t, []accessCall{call, call}, s.about.asked)
	assert.Equal(t, 2, s.logins(t))
	assert.Zero(t, countSessions(t, s.stand))
}

// TestAppIDTokenExpiry: the application's check of the ID token fails once
// its five minutes are over.
func TestAppIDTokenExpiry(t *testing.T) {
	s := newTokenStand(t)
	token := s.signIn(t).IDToken
	_, err := rp.VerifyIDToken[*oidc.IDTokenClaims](t.Context(), token, s.relyingParty(t, 4*time.Minute).IDTokenVerifier())
	require.NoError(t, err, "positive control")
	_, err = rp.VerifyIDToken[*oidc.IDTokenClaims](t.Context(), token, s.relyingParty(t, 5*time.Minute+time.Second).IDTokenVerifier())
	assert.ErrorIs(t, err, oidc.ErrExpired)
}

// TestAppTokenClaims: the access token is for the application alone and
// names neither an organization nor an agent; its id names the client row.
func TestAppTokenClaims(t *testing.T) {
	s := newTokenStand(t)
	first, second := jwtPayload(t, s.signIn(t).AccessToken), jwtPayload(t, s.signIn(t).AccessToken)
	assert.ElementsMatch(t, []string{"iss", "sub", "aud", "exp", "iat", "nbf", "client_id", "jti"}, slices.Collect(maps.Keys(first)))
	assert.Equal(t, []any{s.client}, first["aud"])
	assert.Equal(t, s.fx.MemberID.String(), first["sub"])
	assert.InDelta(t, 300, first["exp"].(float64)-first["iat"].(float64), 1)
	var id string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT id FROM oidc_app_client WHERE client_id = $1", s.client).Scan(&id))
	assert.Regexp(t, "^app:"+id+":[0-9a-f]{32}$", first["jti"])
	assert.NotEqual(t, first["jti"], second["jti"])
}

// TestAppTokenNotAPIToken: neither token of an application is a token of
// the API; the gateway reads Werbot-Token with the same verifier.
func TestAppTokenNotAPIToken(t *testing.T) {
	s := newTokenStand(t)
	_, err := s.p.VerifyAccessToken(t.Context(), sponsorToken(t, s.stand, s.fx.MemberID))
	require.NoError(t, err, "positive control")
	r := s.signIn(t)
	for name, token := range map[string]string{"access token": r.AccessToken, "ID token": r.IDToken} {
		_, err := s.p.VerifyAccessToken(t.Context(), token)
		assert.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
	}
}

// TestAppTokenNotMCPToken: nor of the MCP endpoint.
func TestAppTokenNotMCPToken(t *testing.T) {
	s := newTokenStand(t)
	_, err := s.p.VerifyMCPAccessToken(t.Context(), s.mcpTokens(t).AccessToken)
	require.NoError(t, err, "positive control")
	r := s.signIn(t)
	for name, token := range map[string]string{"access token": r.AccessToken, "ID token": r.IDToken} {
		_, err := s.p.VerifyMCPAccessToken(t.Context(), token)
		assert.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
	}
}

// TestAppClientNotServed: a provider without applications refuses the good
// secret of one at every endpoint that authenticates clients, and its token.
func TestAppClientNotServed(t *testing.T) {
	s := newTokenStand(t)
	token := s.signIn(t).AccessToken
	call := func(path string) int {
		method := http.MethodPost
		authz := basic(s.client, s.secret)
		if path == "/oauth/userinfo" {
			method, authz = http.MethodGet, "Bearer "+token
		}
		res := s.send(t, method, path, url.Values{"token": {token}}, authz)
		_ = res.Body.Close()
		return res.StatusCode
	}
	paths := []string{"/oauth/introspect", "/oauth/revoke", "/oauth/userinfo"}
	for _, path := range paths {
		require.Equal(t, http.StatusOK, call(path), "positive control: "+path)
	}
	_, s.srv = serveProvider(t, s.pool, s.keys, nil, s.srv.URL)
	for _, path := range paths {
		assert.Equal(t, http.StatusUnauthorized, call(path), path)
	}
}

// TestAppIntrospectAndRevoke: an authenticated application learns nothing
// from introspection, and nobody ends its access token by revoking it.
func TestAppIntrospectAndRevoke(t *testing.T) {
	s := newTokenStand(t)
	r, cli := s.signIn(t), newSession(t, s.stand)
	auth := basic(s.client, s.secret)
	for name, token := range map[string]string{"own": r.AccessToken, "own ID token": r.IDToken, "of the CLI": cli.AccessToken, "refresh": cli.RefreshToken} {
		res := s.send(t, http.MethodPost, "/oauth/introspect", url.Values{"token": {token}}, auth)
		var body map[string]any
		require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
		_ = res.Body.Close()
		assert.Equal(t, http.StatusOK, res.StatusCode, "the client is known: %s", name)
		assert.Equal(t, map[string]any{"active": false}, body, name)
	}
	res := s.send(t, http.MethodPost, "/oauth/introspect", url.Values{"token": {r.AccessToken}}, basic(s.client, "wrong"))
	_ = res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "a wrong secret")

	res = s.send(t, http.MethodPost, "/oauth/revoke", url.Values{"token": {r.AccessToken}}, auth)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, http.StatusOK, revoke(t, s.stand, r.AccessToken))
	status, _, _ := s.userinfo(t, r.AccessToken)
	assert.Equal(t, http.StatusOK, status, "the token lives its five minutes")
	reason, _ := session(t, s.stand)
	assert.Empty(t, reason, "the member's CLI session is live")
}

// TestAppExchangeSecretsNotLogged: secrets, codes and tokens of good and
// refused exchanges reach neither the log nor the audit nor a refusal.
func TestAppExchangeSecretsNotLogged(t *testing.T) {
	logs := captureLogs(t)
	s := newTokenStand(t)
	r := s.signIn(t)
	hidden := []string{oauth.AppSecretPrefix, r.AccessToken, r.IDToken}

	code, verifier, _ := s.code(t, nil)
	wrong := s.form(code, verifier)
	wrong.Set("client_secret", s.secret+"A")
	refusals := []appTokens{s.post(t, wrong)}
	s.about.err = errors.New("cause-marker")
	refusals = append(refusals, s.post(t, s.form(code, verifier)))
	s.userinfo(t, r.AccessToken)
	hidden = append(hidden, code, verifier)
	exec(t, s.stand, "UPDATE oidc_app_client SET key_id = 'unknown'")
	refusals = append(refusals, s.post(t, s.form(code, verifier)))
	s.about.err = nil
	code, verifier, _ = s.code(t, nil)
	refusals = append(refusals, s.post(t, s.form(code, verifier)))
	requireRefused(t, refusals[3], http.StatusUnauthorized, "invalid_client", "a secret that cannot be opened")
	hidden = append(hidden, code, verifier)

	answers, err := json.Marshal(refusals)
	require.NoError(t, err)
	var audit string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT string_agg(e::text, ' ') FROM audit_event e").Scan(&audit))
	require.Equal(t, 2, strings.Count(logs.String(), "cause-marker"), "the log has the causes: exchange and userinfo")
	require.Contains(t, audit, "idp.oidc.login")
	for name, text := range map[string]string{"log": logs.String(), "audit": audit, "answers": string(answers)} {
		for i, h := range hidden {
			assert.False(t, strings.Contains(text, h), "%s carries hidden value %d", name, i)
		}
	}
}
