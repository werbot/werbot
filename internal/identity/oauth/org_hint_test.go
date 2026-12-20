package oauth_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// twoOrgs names the organization of s "Acme" and makes its member also a
// member of a second one, "Globex": the member's browser in each of them.
func twoOrgs(t *testing.T, s stand) (acme, globex principal.Principal) {
	t.Helper()
	other := dbtest.Org(t, s.pool)
	exec(t, s, "UPDATE organization SET name = 'Acme' WHERE id = $1", s.fx.OrgID)
	exec(t, s, "UPDATE organization SET name = 'Globex' WHERE id = $1", other)
	exec(t, s, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", other, s.fx.MemberID)
	acme = cookieAs(s.fx, s.fx.MemberID)
	globex = acme
	globex.OrgID = other
	return acme, globex
}

func hintParam(hint string) url.Values { return url.Values{"werbot_org": {hint}} }

// startDeviceFor starts a device flow that asks for the organization hint.
func startDeviceFor(t *testing.T, s stand, hint string) deviceResponse {
	t.Helper()
	form := hintParam(hint)
	form.Set("client_id", "werbot-cli")
	form.Set("scope", "openid offline_access")
	var dr deviceResponse
	require.Equal(t, http.StatusOK, postJSON(t, s.srv.URL+"/oauth/device_authorization", form, &dr), dr.Error)
	return dr
}

func count(t *testing.T, s stand, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+sql, args...).Scan(&n))
	return n
}

// requireMismatch asserts the refusal: FailedPrecondition "organization
// mismatch", also as the RPC answer.
func requireMismatch(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.ErrorContains(t, err, "organization mismatch")
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(apperr.ToConnect(err)))
}

// requireUntouched asserts that a refused approval left the pending request
// id as it was and created no session and no audit event.
func requireUntouched(t *testing.T, s stand, id uuid.UUID) {
	t.Helper()
	require.Equal(t, 1, count(t, s, `oauth_auth_request WHERE id = $1 AND user_id IS NULL AND org_id IS NULL
		AND agent_id IS NULL AND code_hash IS NULL AND expires_at > now()`, id))
	require.Zero(t, count(t, s, "cli_session"))
	require.Zero(t, count(t, s, "audit_event"))
}

// TestAuthorizeStoresOrgHint: werbot_org reaches the consent page and the
// device page without control characters, as valid UTF-8 of at most 128
// bytes; a request without it has no hint.
func TestAuthorizeStoresOrgHint(t *testing.T) {
	s := newStand(t)
	member := cookieAs(s.fx, s.fx.MemberID)
	rpc := consentClient(t, s, &member)
	_, challenge := pkce()
	for name, c := range map[string]struct{ sent, want string }{
		"name":               {"Acme", "Acme"},
		"control characters": {"Ac\x00m\r\ne\x1b\u0085", "Acme"},
		"200 bytes":          {strings.Repeat("a", 200), strings.Repeat("a", 128)},
		"cut at a character": {"a" + strings.Repeat("é", 100), "a" + strings.Repeat("é", 63)},
		"invalid UTF-8":      {"Acme\xff", "Acme\uFFFD"},
		"empty":              {"", ""},
		"only control":       {"\x00\r\n\u0085", ""},
	} {
		id := authorize(t, s.srv, challenge, hintParam(c.sent))
		info, err := s.p.GetAuthRequest(t.Context(), member, id)
		require.NoError(t, err, name)
		assert.Equal(t, c.want, info.OrgHint, name)
		req, err := rpc.GetAuthRequest(t.Context(), connect.NewRequest(&werbotv1.GetAuthRequestRequest{Id: id.String()}))
		require.NoError(t, err, name)
		assert.Equal(t, c.want, req.Msg.GetOrgHint(), name)

		dr := startDeviceFor(t, s, c.sent)
		dev, err := rpc.LookupDeviceCode(t.Context(), connect.NewRequest(&werbotv1.LookupDeviceCodeRequest{UserCode: dr.UserCode}))
		require.NoError(t, err, name)
		assert.Equal(t, c.want, dev.Msg.GetOrgHint(), name)
	}
	info, err := s.p.GetAuthRequest(t.Context(), member, authorize(t, s.srv, challenge, nil))
	require.NoError(t, err)
	assert.Empty(t, info.OrgHint)

	// In both query and body: the body's value, the one that is compared.
	var dr deviceResponse
	form := hintParam("Body")
	form.Set("client_id", "werbot-cli")
	form.Set("scope", "openid offline_access")
	require.Equal(t, http.StatusOK, postJSON(t, s.srv.URL+"/oauth/device_authorization?werbot_org=Query", form, &dr), dr.Error)
	info, err = s.p.LookupDeviceCode(t.Context(), member, dr.UserCode)
	require.NoError(t, err)
	assert.Equal(t, "Body", info.OrgHint)
}

// TestApproveAuthRequestOrgMismatch: a CLI request that names an
// organization is approved only in that organization. A refusal creates
// nothing and the same request is then approved in the right one.
func TestApproveAuthRequestOrgMismatch(t *testing.T) {
	s := newStand(t)
	acme, globex := twoOrgs(t, s)
	verifier, challenge := pkce()

	id := authorize(t, s.srv, challenge, hintParam(globex.OrgID.String()))
	_, err := s.p.ApproveAuthRequest(t.Context(), acme, id)
	requireMismatch(t, err)
	requireUntouched(t, s, id)
	info, err := s.p.GetAuthRequest(t.Context(), globex, id)
	require.NoError(t, err)
	assert.Equal(t, globex.OrgID.String(), info.OrgHint)

	redirect, err := s.p.ApproveAuthRequest(t.Context(), globex, id)
	require.NoError(t, err)
	tr := exchangeCode(t, s.srv, callback(t, s.srv, redirect).Query().Get("code"), verifier, testRedirect)
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	claims, err := s.p.VerifyAccessToken(t.Context(), tr.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, globex.OrgID, claims.OrgID)

	for _, hint := range []string{"Globex", "no such organization", uuid.NewString()} {
		_, err := s.p.ApproveAuthRequest(t.Context(), acme, authorize(t, s.srv, challenge, hintParam(hint)))
		requireMismatch(t, err)
	}
	for _, hint := range []string{"aCME", acme.OrgID.String(), ""} {
		_, err := s.p.ApproveAuthRequest(t.Context(), acme, authorize(t, s.srv, challenge, hintParam(hint)))
		require.NoError(t, err, hint)
	}
}

// TestDeviceOrgHint: the same for a device code: a refusal leaves it
// pending, its poll goes on and it is then approved in the right organization.
func TestDeviceOrgHint(t *testing.T) {
	s := newStand(t)
	acme, globex := twoOrgs(t, s)
	dr := startDeviceFor(t, s, "GLOBEX")
	info, err := s.p.LookupDeviceCode(t.Context(), acme, dr.UserCode)
	require.NoError(t, err)
	assert.Equal(t, "GLOBEX", info.OrgHint)

	requireMismatch(t, s.p.ApproveDeviceCode(t.Context(), acme, dr.UserCode))
	require.Equal(t, 1, count(t, s, "oauth_device_code WHERE status = 'pending' AND user_id IS NULL AND org_id IS NULL AND expires_at > now()"))
	require.Zero(t, count(t, s, "cli_session"))
	require.Zero(t, count(t, s, "audit_event"))
	assert.Equal(t, "authorization_pending", poll(t, s.srv, dr.DeviceCode).Error)

	require.NoError(t, s.p.ApproveDeviceCode(t.Context(), globex, dr.UserCode))
	tr := poll(t, s.srv, dr.DeviceCode)
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	claims, err := s.p.VerifyAccessToken(t.Context(), tr.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, globex.OrgID, claims.OrgID)
}

// TestOrgHintEndsWithRequest: every authorization request carries its own
// hint, and the session opened from it keeps its organization: werbot_org
// on the token endpoint changes nothing.
func TestOrgHintEndsWithRequest(t *testing.T) {
	s := newStand(t)
	acme, globex := twoOrgs(t, s)
	verifier, challenge := pkce()
	first := authorize(t, s.srv, challenge, hintParam("Acme"))
	second := authorize(t, s.srv, challenge, hintParam("Globex"))
	_, err := s.p.ApproveAuthRequest(t.Context(), globex, first)
	requireMismatch(t, err)
	_, err = s.p.ApproveAuthRequest(t.Context(), acme, second)
	requireMismatch(t, err)

	redirect, err := s.p.ApproveAuthRequest(t.Context(), acme, first)
	require.NoError(t, err)
	tr := exchangeCode(t, s.srv, callback(t, s.srv, redirect).Query().Get("code"), verifier, testRedirect)
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	form := hintParam("Globex")
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", "werbot-cli")
	form.Set("refresh_token", tr.RefreshToken)
	var next tokenResponse
	require.Equal(t, http.StatusOK, postJSON(t, s.srv.URL+"/oauth/token", form, &next), next.Error)
	claims, err := s.p.VerifyAccessToken(t.Context(), next.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, acme.OrgID, claims.OrgID)
}

// TestOrgHintNotRecorded: the hint is the text of an unauthenticated
// request: neither the log nor the audit of the sign-in repeats it.
func TestOrgHintNotRecorded(t *testing.T) {
	s := newStand(t)
	acme, globex := twoOrgs(t, s)
	var log bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	verifier, challenge := pkce()
	refused := hintParam("GlObEx")
	refused.Set("scope", "openid")
	code, loc := location(t, authorizeURL(s.srv, testRedirect, challenge, refused))
	require.Equal(t, http.StatusFound, code)
	require.Equal(t, "invalid_scope", loc.Query().Get("error"))
	id := authorize(t, s.srv, challenge, hintParam("GlObEx"))
	_, err := s.p.ApproveAuthRequest(t.Context(), acme, id)
	requireMismatch(t, err)
	redirect, err := s.p.ApproveAuthRequest(t.Context(), globex, id)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, exchangeCode(t, s.srv, callback(t, s.srv, redirect).Query().Get("code"), verifier, testRedirect).Status)
	s.srv.Close() // the handlers are done with the log

	assert.Contains(t, log.String(), "auth request", "the refused request is logged")
	assert.NotContains(t, log.String(), "GlObEx")
	assert.Equal(t, 1, count(t, s, "audit_event WHERE action = 'cli.login'"))
	assert.Zero(t, count(t, s, "audit_event WHERE data::text LIKE '%GlObEx%'"))
}
