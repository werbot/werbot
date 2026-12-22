package oauth_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestAppApprove: the member's browser session approves the login at once;
// the callback hands the application its code. The login is audited once, in
// the application's organization, without the code.
func TestAppApprove(t *testing.T) {
	s := newLoginStand(t)
	member := browserOf(s.fx, s.fx.MemberID)
	id := s.start(t, nil)
	redirect, err := s.approve(t, member, id)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(redirect, testWebURL+"/oauth/authorize/callback?id="+id.String()+"&proof="), "the callback with a proof")
	assert.Equal(t, []accessCall{{s.fx.OrgID, s.fx.MemberID, s.site, netip.MustParseAddr("127.0.0.1")}}, s.apps.calls)

	code, loc := s.follow(t, redirect)
	assert.Equal(t, http.StatusFound, code)
	assert.Equal(t, testAppRedirect, loc.Scheme+"://"+loc.Host+loc.Path)
	assert.True(t, loc.Query().Get("code") != "", "a code")
	assert.Equal(t, []string{"", "st-1", s.srv.URL}, []string{loc.Query().Get("error"), loc.Query().Get("state"), loc.Query().Get("iss")})

	_, err = s.approve(t, member, id)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "approved once")
	require.Equal(t, 1, s.logins(t))
	var org, actor uuid.UUID
	var target, targetID, ip string
	var raw []byte
	require.NoError(t, s.pool.QueryRow(t.Context(), `SELECT org_id, actor_user_id, target_type, target_id, host(ip), data
		FROM audit_event WHERE action = 'idp.oidc.login'`).Scan(&org, &actor, &target, &targetID, &ip, &raw))
	assert.Equal(t, []uuid.UUID{s.fx.OrgID, s.fx.MemberID}, []uuid.UUID{org, actor})
	assert.Equal(t, []string{"resource", s.site.String(), "127.0.0.1"}, []string{target, targetID, ip})
	var data map[string]any
	require.NoError(t, json.Unmarshal(raw, &data))
	assert.Equal(t, map[string]any{"client_id": s.client, "resource_id": s.site.String()}, data)
}

// TestAppApproveConcurrent: of approvals that all found the request pending
// one wins and is audited.
func TestAppApproveConcurrent(t *testing.T) {
	s := newLoginStand(t)
	id := s.start(t, nil)
	var won atomic.Int32
	var wg, all sync.WaitGroup
	const n = 4
	all.Add(n)
	s.apps.barrier = &all
	for range n {
		wg.Go(func() {
			if _, err := s.approve(t, browserOf(s.fx, s.fx.MemberID), id); err == nil {
				won.Add(1)
			} else {
				assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 1, won.Load())
	assert.Equal(t, 1, s.logins(t))
}

// TestApproveSeparatesClientKinds: only an application login is approved
// without a screen, and the consent page knows nothing of it.
func TestApproveSeparatesClientKinds(t *testing.T) {
	s := newLoginStand(t)
	ctx := t.Context()
	member := browserOf(s.fx, s.fx.MemberID)
	_, challenge := pkce()

	for name, id := range map[string]uuid.UUID{"cli": authorize(t, s.srv, challenge, nil), "cimd": s.authorize(t, challenge)} {
		_, err := s.approve(t, member, id)
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), name)
		require.ErrorContains(t, err, "auth request", name)
		require.Equal(t, "pending", s.state(t, id), name)
		_, err = s.p.GetAuthRequest(ctx, member, id)
		require.NoError(t, err, name)
		_, err = s.p.ApproveAuthRequest(ctx, member, id)
		require.NoError(t, err, "%s: consent still approves it", name)
	}
	assert.Empty(t, s.apps.calls)

	app := s.start(t, nil)
	_, err := s.p.GetAuthRequest(ctx, member, app)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	_, err = s.p.ApproveAuthRequest(ctx, member, app)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	_, err = s.p.DenyAuthRequest(ctx, member, app)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Equal(t, "pending", s.state(t, app))
	_, err = s.approve(t, member, app)
	require.NoError(t, err)
}

// TestAppApproveRequiresCookie: a CLI token, an agent and a principal without
// a browser session approve nothing.
func TestAppApproveRequiresCookie(t *testing.T) {
	s := newLoginStand(t)
	id := s.start(t, nil)
	browser := browserOf(s.fx, s.fx.MemberID)
	cli, agent, noSession, noMethod := browser, browser, browser, browser
	cli.AuthMethod, cli.CLISessionID = principal.AuthMethodOAuth, uuid.New()
	agent.AuthMethod, agent.AgentID = principal.AuthMethodOAuth, new(uuid.New())
	noSession.SessionID = uuid.Nil
	noMethod.AuthMethod = ""
	for name, p := range map[string]principal.Principal{"cli": cli, "agent": agent, "no session": noSession, "no method": noMethod} {
		_, err := s.approve(t, p, id)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), name)
	}
	assert.Equal(t, "pending", s.state(t, id))
	assert.Empty(t, s.apps.calls)
	_, err := s.approve(t, browser, id)
	require.NoError(t, err)
}

// denied asserts that p is refused at the application's redirect_uri, the
// request has ended without a code and no login was audited.
func (s loginStand) denied(t *testing.T, p principal.Principal) {
	t.Helper()
	id, logins := s.start(t, nil), s.logins(t)
	redirect, err := s.approve(t, p, id)
	require.NoError(t, err)
	want := url.Values{"error": {"access_denied"}, "state": {"st-1"}, "iss": {s.srv.URL}}
	assert.Equal(t, testAppRedirect+"?"+want.Encode(), redirect)
	assert.Equal(t, "ended", s.state(t, id))
	assert.Equal(t, logins, s.logins(t), "a refused login is audited as a login")

	_, err = s.approve(t, browserOf(s.fx, s.fx.MemberID), id)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "the request has ended")
	s.callbackRefused(t, "after the refusal", id, callbackOf(id))
}

// TestAppApproveDenied: no permission to open the application, or no
// membership any more, is access_denied.
func TestAppApproveDenied(t *testing.T) {
	s := newLoginStand(t)
	member := browserOf(s.fx, s.fx.MemberID)
	_, err := s.approve(t, member, s.start(t, nil))
	require.NoError(t, err)

	s.denied(t, browserOf(s.fx, s.fx.OtherMemberID))
	s.apps.err = fmt.Errorf("refused: %w", apperr.ErrPermissionDenied)
	s.denied(t, member)
	s.apps.err = nil
	exec(t, s.stand, "DELETE FROM membership WHERE user_id = $1", s.fx.MemberID)
	s.apps.calls = nil
	s.denied(t, member)
	assert.Empty(t, s.apps.calls, "access is asked for members only")
}

// TestAppApproveAccessError: an access check that fails is an error, not a
// refusal: no redirect, and the request can be approved later.
func TestAppApproveAccessError(t *testing.T) {
	s := newLoginStand(t)
	id := s.start(t, nil)
	s.apps.err = errors.New("no policy")
	redirect, err := s.approve(t, browserOf(s.fx, s.fx.MemberID), id)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	assert.Empty(t, redirect)
	assert.Equal(t, "pending", s.state(t, id))
	assert.Zero(t, s.logins(t))
	s.apps.err = nil
	_, err = s.approve(t, browserOf(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
}

// TestAppAuthorizeForeignOrg: a session in another organization is refused
// before anyone asks for access, also when its user is a member of the
// application's organization too.
func TestAppAuthorizeForeignOrg(t *testing.T) {
	s := newLoginStand(t)
	other := dbtest.Seed(t, s.pool)
	s.apps.allowed[other.OwnerID] = true
	s.denied(t, browserOf(other, other.OwnerID))
	exec(t, s.stand, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.fx.OrgID, other.OwnerID)
	s.denied(t, browserOf(other, other.OwnerID))
	assert.Empty(t, s.apps.calls)
}

// TestAppAuthorizeStaleOrigin: once the application has another address or
// its client another redirect_uri, no step of a login redirects to the old one.
func TestAppAuthorizeStaleOrigin(t *testing.T) {
	member := func(s loginStand) principal.Principal { return browserOf(s.fx, s.fx.MemberID) }
	const mismatch = "redirect_uri does not match the application address"
	noDomain := fmt.Errorf("apps domain is not configured: %w", apperr.ErrFailedPrecondition)
	for name, c := range map[string]struct {
		change func(*testing.T, loginStand)
		want   string
	}{
		"address":        {func(_ *testing.T, s loginStand) { s.moveApp("https://metrics.apps.example.test", nil) }, mismatch},
		"longer address": {func(_ *testing.T, s loginStand) { s.moveApp(testAppOrigin[:len(testAppOrigin)-1], nil) }, mismatch},
		"no address":     {func(_ *testing.T, s loginStand) { s.moveApp(testAppOrigin, noDomain) }, "apps domain is not configured"},
		"redirect_uri":   {func(t *testing.T, s loginStand) { s.setClient(t, s.fx, s.site, true, testAppOrigin+"/login") }, mismatch},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLoginStand(t)
			_, challenge := pkce()
			pending, approved := s.start(t, nil), s.start(t, nil)
			callback, err := s.approve(t, member(s), approved)
			require.NoError(t, err)

			c.change(t, s)
			for _, p := range []principal.Principal{member(s), browserOf(s.fx, s.fx.OtherMemberID)} {
				redirect, err := s.approve(t, p, pending)
				assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
				assert.ErrorContains(t, err, c.want)
				assert.Empty(t, redirect)
			}
			assert.Equal(t, "pending", s.state(t, pending))
			assert.Equal(t, 1, s.logins(t))

			s.callbackRefused(t, "of the approved login", approved, callback)
			s.refused(t, "a new login", s.appURL(challenge, nil))
		})
	}
}

// TestAppApproveClientEnded: with the client deleted the request cannot be
// approved and the callback of an approved one gives no code and no redirect.
func TestAppApproveClientEnded(t *testing.T) {
	s := newLoginStand(t)
	member := browserOf(s.fx, s.fx.MemberID)
	pending, approved := s.start(t, nil), s.start(t, nil)
	callback, err := s.approve(t, member, approved)
	require.NoError(t, err)
	exec(t, s.stand, "DELETE FROM oidc_app_client")
	_, err = s.approve(t, member, pending)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	s.callbackRefused(t, "of the approved login", approved, callback)
}

// TestAppApproveNotServed: a provider without applications approves none.
func TestAppApproveNotServed(t *testing.T) {
	s := newLoginStand(t)
	id := s.start(t, nil)
	on := s.p
	s.p, _ = serveProvider(t, s.pool, s.keys, nil, "")
	_, err := s.approve(t, browserOf(s.fx, s.fx.MemberID), id)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, "pending", s.state(t, id))
	s.p = on
	_, err = s.approve(t, browserOf(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
}

// TestAppCodeNeedsSecret: an application client is confidential. Its code
// gives no token without a secret, whether it uses PKCE or not.
func TestAppCodeNeedsSecret(t *testing.T) {
	s := newLoginStand(t)
	for _, required := range []bool{true, false} {
		s.setClient(t, s.fx, s.site, required, testAppRedirect)
		verifier, challenge := pkce()
		extra := url.Values{"code_challenge": {challenge}}
		if !required {
			verifier, extra = "", noPKCE
		}
		id := s.start(t, extra)
		redirect, err := s.approve(t, browserOf(s.fx, s.fx.MemberID), id)
		require.NoError(t, err)
		_, loc := s.follow(t, redirect)
		var tr tokenResponse
		status := postJSON(t, s.srv.URL+"/oauth/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {s.client},
			"code": loc.Query()["code"], "code_verifier": {verifier}, "redirect_uri": {testAppRedirect}}, &tr)
		assert.Equal(t, http.StatusUnauthorized, status)
		assert.Equal(t, "invalid_client", tr.Error, "PKCE: %v", required)
		assert.True(t, tr.AccessToken+tr.IDToken+tr.RefreshToken == "", "a token without a secret")
		assert.Equal(t, "code", s.state(t, id), "the code is not used up")
	}
}
