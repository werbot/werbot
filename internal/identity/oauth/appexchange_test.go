package oauth_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestAppClientSecretPost: the secret goes in the form or as Basic, never
// as both.
func TestAppClientSecretPost(t *testing.T) {
	s := newTokenStand(t)
	s.signIn(t) // the form

	code, verifier, id := s.code(t, nil)
	form := s.form(code, verifier)
	both := postToken(t, s.stand, form, basic(s.client, s.secret))
	assert.Equal(t, []any{http.StatusBadRequest, "invalid_request"}, []any{both.Status, both.Error})
	assert.Equal(t, "code", s.state(t, id))
	form.Del("client_id")
	form.Del("client_secret")
	r := postToken(t, s.stand, form, basic(s.client, s.secret))
	assert.Equal(t, http.StatusOK, r.Status, r.Error)
	assert.True(t, r.AccessToken != "", "an access token")
}

// TestAppTokenForeignSecret: only the client's own secret gives its tokens,
// and only the client's own code; a refusal leaves the code usable.
func TestAppTokenForeignSecret(t *testing.T) {
	s := newTokenStand(t)
	other, otherSecret := s.otherClient(t)
	code, verifier, id := s.code(t, nil)
	for _, c := range []struct {
		name, client, secret, want string
		status                     int
	}{
		{"secret of another client", s.client, otherSecret, "invalid_client", http.StatusUnauthorized},
		{"empty secret", s.client, "", "invalid_client", http.StatusUnauthorized},
		{"a longer secret", s.client, s.secret + "A", "invalid_client", http.StatusUnauthorized},
		{"a shorter secret", s.client, s.secret[:len(s.secret)-1], "invalid_client", http.StatusUnauthorized},
		{"unknown client", oauth.AppClientPrefix + "unknown", s.secret, "invalid_client", http.StatusUnauthorized},
		{"code of another client", other, otherSecret, "invalid_grant", http.StatusBadRequest},
		{"code of an application for the CLI", oauth.ClientCLI, "", "invalid_grant", http.StatusBadRequest},
	} {
		form := s.form(code, verifier)
		form.Set("client_id", c.client)
		form.Set("client_secret", c.secret)
		requireRefused(t, s.post(t, form), c.status, c.want, c.name)
		assert.Equal(t, "code", s.state(t, id), c.name)
	}
	assert.Equal(t, http.StatusOK, s.post(t, s.form(code, verifier)).Status, "positive control: the own secret")
}

// TestAppClientEndedMidFlow: the exchange reads the client as it is then. A
// secret rotated after the code was issued stops at once and the new one
// works; the code of a deleted client is worth nothing.
func TestAppClientEndedMidFlow(t *testing.T) {
	s := newTokenStand(t)
	s.signIn(t) // nothing read here may outlive the rotation
	code, verifier, _ := s.code(t, nil)
	before := s.form(code, verifier)
	s.secret = s.rotateSecret(t, s.fx, s.site)
	requireRefused(t, s.post(t, before), http.StatusUnauthorized, "invalid_client", "the old secret")
	require.Equal(t, http.StatusOK, s.post(t, s.form(code, verifier)).Status, "positive control: the new secret")

	code, verifier, _ = s.code(t, nil)
	exec(t, s.stand, "DELETE FROM oidc_app_client WHERE client_id = $1", s.client)
	requireRefused(t, s.post(t, s.form(code, verifier)), http.StatusUnauthorized, "invalid_client", "deleted client")
}

// TestAppTokenRequiresPKCE: a code issued with a challenge needs its
// verifier, the redirect_uri of the request and no resource. Each refusal
// leaves the code usable.
func TestAppTokenRequiresPKCE(t *testing.T) {
	s := newTokenStand(t)
	code, verifier, id := s.code(t, nil)
	foreign, _ := pkce()
	for _, c := range []struct {
		name string
		set  url.Values
		want string
	}{
		{"no verifier", url.Values{"code_verifier": {}}, "invalid_request"},
		{"wrong verifier", url.Values{"code_verifier": {foreign}}, "invalid_grant"},
		{"another redirect_uri", url.Values{"redirect_uri": {testAppRedirect + "/"}}, "invalid_grant"},
		{"no redirect_uri", url.Values{"redirect_uri": {}}, "invalid_grant"},
		{"a resource", url.Values{"resource": {s.resource}}, "invalid_target"},
	} {
		form := s.form(code, verifier)
		for k, v := range c.set {
			form[k] = v
		}
		requireRefused(t, s.post(t, form), http.StatusBadRequest, c.want, c.name)
		assert.Equal(t, "code", s.state(t, id), c.name)
	}
	assert.Equal(t, http.StatusOK, s.post(t, s.form(code, verifier)).Status, "positive control")
}

// TestAppAuthorizePKCEOptional: a client whose PKCE rule is off signs in
// without a challenge, on its secret and the exact redirect_uri; a challenge
// it sends all the same is checked.
func TestAppAuthorizePKCEOptional(t *testing.T) {
	s := newTokenStand(t)
	s.setClient(t, s.fx, s.site, false, testAppRedirect)
	code, verifier, _ := s.code(t, noPKCE)
	require.Empty(t, verifier)
	bare := s.form(code, "")
	bare.Del("client_secret")
	requireRefused(t, s.post(t, bare), http.StatusUnauthorized, "invalid_client", "no secret")
	moved := s.form(code, "")
	moved.Set("redirect_uri", testAppOrigin+"/other")
	requireRefused(t, s.post(t, moved), http.StatusBadRequest, "invalid_grant", "another redirect_uri")
	require.Equal(t, http.StatusOK, s.post(t, s.form(code, "")).Status, "the secret alone")

	code, verifier, _ = s.code(t, nil)
	foreign, _ := pkce()
	requireRefused(t, s.post(t, s.form(code, foreign)), http.StatusBadRequest, "invalid_grant", "wrong verifier")
	require.Equal(t, http.StatusOK, s.post(t, s.form(code, verifier)).Status, "the challenge's verifier")
}

// TestAppCodeSingleUse: a code gives tokens once, also when several
// exchanges of it have found the request at the same time.
func TestAppCodeSingleUse(t *testing.T) {
	s := newTokenStand(t)
	code, verifier, _ := s.code(t, nil)
	require.Equal(t, http.StatusOK, s.post(t, s.form(code, verifier)).Status)
	requireRefused(t, s.post(t, s.form(code, verifier)), http.StatusBadRequest, "invalid_grant", "the second use")

	// Holding the row lets the exchanges pass every check before the first
	// one uses the code. Only waits for that row count: they also wait for each
	// other in the rate limit. The lock has a pool of its own: they fill the
	// stand's.
	ctx := context.Background()
	code, verifier, id := s.code(t, nil)
	pool, err := pgxpool.NewWithConfig(ctx, s.pool.Config())
	require.NoError(t, err)
	defer pool.Close()
	lock, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = lock.Rollback(ctx) }()
	_, err = lock.Exec(ctx, "SELECT 1 FROM oauth_auth_request WHERE id = $1 FOR UPDATE", id)
	require.NoError(t, err)
	results := make([]appTokens, 10)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i] = s.post(t, s.form(code, verifier)) })
	}
	login := dbtest.LoginPool(t, s.pool)
	assert.Eventually(t, func() bool {
		var n int
		err := login.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%DELETE FROM oauth_auth_request%'`).Scan(&n)
		return err == nil && n >= 2
	}, 10*time.Second, 10*time.Millisecond, "exchanges wait for the row")
	require.NoError(t, lock.Commit(ctx))
	wg.Wait()
	ok := 0
	for _, r := range results {
		if r.Status == http.StatusOK {
			ok++
			continue
		}
		requireRefused(t, r, http.StatusBadRequest, "invalid_grant", "a loser")
	}
	assert.Equal(t, 1, ok)
}

// TestAppExchangeMembershipEnded: a member disabled or removed after the
// approval gets no token, and the code is used up. Membership alone decides:
// Claims, which would answer for a disabled member, is not asked.
func TestAppExchangeMembershipEnded(t *testing.T) {
	s := newTokenStand(t)
	for _, c := range []struct {
		name     string
		end, fix func()
	}{
		{"disabled", func() { s.disable(t, true) }, func() { s.disable(t, false) }},
		{"removed", func() { s.removeMember(t) }, func() {}},
	} {
		s.signIn(t) // positive control
		code, verifier, _ := s.code(t, nil)
		c.end()
		s.about.asked = nil
		requireRefused(t, s.post(t, s.form(code, verifier)), http.StatusBadRequest, "invalid_grant", c.name)
		assert.Empty(t, s.about.asked, c.name)
		assert.Zero(t, s.requests(t), c.name)
		c.fix()
	}
}

// TestAppExchangeReadsFail: without the membership or what the application
// learns about the user there is no token: a user who is gone is
// invalid_grant, a failed read a server_error that does not say why, and a database that is
// away the call to try again.
func TestAppExchangeReadsFail(t *testing.T) {
	s := newTokenStand(t)
	s.signIn(t) // positive control
	for _, c := range []struct {
		name string
		fail *error
		err  error
		code string
		want int
	}{
		{"claims: gone", &s.about.err, apperr.ErrNotFound, "invalid_grant", http.StatusBadRequest},
		{"claims: failed", &s.about.err, errors.New("cause-marker"), "server_error", http.StatusInternalServerError},
		{"membership: failed", &s.about.users.err, errors.New("cause-marker"), "server_error", http.StatusInternalServerError},
		{"claims: away", &s.about.err, apperr.ErrUnavailable, "temporarily_unavailable", http.StatusServiceUnavailable},
		{"membership: away", &s.about.users.err, apperr.ErrUnavailable, "temporarily_unavailable", http.StatusServiceUnavailable},
	} {
		s.about.err, s.about.users.err = nil, nil
		code, verifier, _ := s.code(t, nil)
		*c.fail = c.err
		r := s.post(t, s.form(code, verifier))
		requireRefused(t, r, c.want, c.code, c.name)
		assert.False(t, strings.Contains(r.Description, "cause-marker"), "the answer names the cause")
	}
}

// TestAppNoRefreshToken: offline_access gives an application nothing.
func TestAppNoRefreshToken(t *testing.T) {
	s := newTokenStand(t)
	code, verifier, _ := s.code(t, url.Values{"scope": {"openid offline_access groups"}})
	r := s.post(t, s.form(code, verifier))
	require.Equal(t, http.StatusOK, r.Status, r.Error)
	assert.True(t, r.RefreshToken == "", "a refresh token")
	assert.Equal(t, "openid groups", r.Scope)
	assert.Zero(t, countSessions(t, s.stand), "no cli_session")
}

// TestAppClientOtherGrants: an authenticated application client has the code
// grant only, whatever token it holds; its own access token is no subject of
// a token exchange either. op answers a poll of another client's device code
// with access_denied.
func TestAppClientOtherGrants(t *testing.T) {
	s := newTokenStand(t)
	auth := basic(s.client, s.secret)
	own := s.signIn(t).AccessToken // positive control: the client and secret are good
	cli := newSession(t, s.stand)
	require.Equal(t, http.StatusOK, postToken(t, s.stand, exchangeForm(cli.AccessToken), "").Status, "positive control: the CLI")
	require.Equal(t, 1, s.agents.count())

	const deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"
	device := startDevice(t, s.srv)
	exchange := exchangeForm(cli.AccessToken)
	exchange.Del("client_id")
	for _, c := range []struct {
		name, want, auth string
		form             url.Values
	}{
		{"refresh", "unauthorized_client", auth, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {cli.RefreshToken}}},
		{"device code of the CLI", "access_denied", auth, url.Values{"grant_type": {deviceGrant}, "device_code": {device.DeviceCode}}},
		{"token exchange", "invalid_client", auth, exchange},
		{"token exchange without a secret", "invalid_client", basic(s.client, ""), exchange},
		{"own token as the subject of the CLI", "invalid_grant", "", exchangeForm(own)},
		{"client credentials", "unsupported_grant_type", auth, url.Values{"grant_type": {"client_credentials"}}},
	} {
		r := postToken(t, s.stand, c.form, c.auth)
		assert.Equal(t, c.want, r.Error, c.name)
		assert.True(t, r.AccessToken+r.RefreshToken == "", c.name)
	}
	res := s.send(t, http.MethodPost, "/oauth/device_authorization", url.Values{"scope": {"openid"}}, auth)
	defer func() { _ = res.Body.Close() }()
	var refusal map[string]any
	require.NoError(t, json.NewDecoder(res.Body).Decode(&refusal))
	assert.Equal(t, "unauthorized_client", refusal["error"], "no device code of its own")
	assert.Equal(t, "pending", deviceStatus(t, s.stand, device.UserCode))
	assert.Equal(t, 1, s.agents.count(), "no agent run")
	assert.Equal(t, http.StatusOK, refresh(t, s.stand, cli.RefreshToken).Status, "the CLI's refresh token is still good")
}

// TestAppCodeEndsWithSession: a code that a browser session approved ends with that
// session, as that of the CLI does: a sign-out or a new password between the approval
// and the exchange leaves the application without a token.
func TestAppCodeEndsWithSession(t *testing.T) {
	s := newTokenStand(t)
	id := func(user uuid.UUID) uuid.UUID { return cookieAs(s.fx, user).SessionID }
	code, verifier, _ := s.code(t, nil)
	exec(t, s.stand, "DELETE FROM user_session WHERE id = $1", id(s.fx.OtherMemberID))
	require.Equal(t, http.StatusOK, s.post(t, s.form(code, verifier)).Status, "control: another session ended")

	code, verifier, _ = s.code(t, nil)
	exec(t, s.stand, "DELETE FROM user_session WHERE id = $1", id(s.fx.MemberID))
	r := s.post(t, s.form(code, verifier))
	assert.Equal(t, http.StatusBadRequest, r.Status)
	assert.Equal(t, "invalid_grant", r.Error)
	assert.Empty(t, r.IDToken)
}

// TestAppApproveEndedSession: a session that ended after the request was authenticated
// approves nothing.
func TestAppApproveEndedSession(t *testing.T) {
	s := newLoginStand(t)
	request := s.start(t, nil)
	exec(t, s.stand, "DELETE FROM user_session WHERE id = $1", cookieAs(s.fx, s.fx.MemberID).SessionID)
	_, err := s.approve(t, cookieAs(s.fx, s.fx.MemberID), request)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "%v", err)
	assert.Zero(t, s.logins(t))
}
