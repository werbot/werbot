package oauth_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/url"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
)

// op reads parameter names without regard to letter case and, of two names it
// takes for one, either: tests that would pass by chance repeat this often.
const nameTries = 20

// postMultipart sends fields to /oauth/token of base as multipart/form-data,
// with a secret also as Basic, and returns the answer and its description.
func postMultipart(t *testing.T, base string, fields url.Values, client, secret string) (tr tokenResponse, description string) {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for name, values := range fields {
		require.NoError(t, w.WriteField(name, values[0]))
	}
	require.NoError(t, w.Close())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/oauth/token", &body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", w.FormDataContentType())
	if secret != "" {
		req.SetBasicAuth(client, secret)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	answer := struct {
		*tokenResponse
		Description *string `json:"error_description"`
	}{&tr, &description}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&answer))
	tr.Status = res.StatusCode
	return tr, description
}

// TestCLIParameterNames: of a werbot-cli request only parameters with
// lower-case ASCII names count, in the query and in the form.
func TestCLIParameterNames(t *testing.T) {
	s := newStand(t)
	_, challenge := pkce()
	for range nameTries {
		id := authorize(t, s.srv, challenge, url.Values{"Redirect_URI": {"http://localhost:1/callback"}, "\u017ftate": {"x"}})
		var redirect, state string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT redirect_uri, state FROM oauth_auth_request WHERE id = $1", id).Scan(&redirect, &state))
		require.Equal(t, []string{testRedirect, "st-1"}, []string{redirect, state})
	}
	code, loc := location(t, authorizeURL(s.srv, testRedirect, challenge, url.Values{"code_challenge": {}, "Code_Challenge": {challenge}}))
	assert.Equal(t, http.StatusFound, code)
	assert.Equal(t, "invalid_request", loc.Query().Get("error"), "a challenge under another name is none")

	var dr deviceResponse
	assert.Equal(t, http.StatusOK, postJSON(t, s.srv.URL+"/oauth/device_authorization", url.Values{"client_id": {oauth.ClientCLI}, "scope": {"openid offline_access"}}, &dr))
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "client_id": {oauth.ClientCLI}}
	for name, want := range map[string]string{"device_code": "authorization_pending", "Device_Code": "access_denied"} {
		f := form.Clone()
		f.Set(name, dr.DeviceCode)
		var tr tokenResponse
		postJSON(t, s.srv.URL+"/oauth/token", f, &tr)
		assert.Equal(t, want, tr.Error, name)
	}
}

// TestAppParameterNames: a request that names an application is stored as
// that application's, whatever another letter case says; so the PKCE rule of
// an application never applies to werbot-cli.
func TestAppParameterNames(t *testing.T) {
	s := newLoginStand(t)
	s.setClient(t, s.fx, s.site, false, testAppRedirect)
	extra := url.Values{"Client_Id": {oauth.ClientCLI}, "Redirect_Uri": {testRedirect}, "Scope": {"openid offline_access"}}
	for name := range noPKCE {
		extra[name] = nil
	}
	for range nameTries {
		s.start(t, extra)
	}
	var stored int
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM oauth_auth_request WHERE client_kind = 'app' AND client_id = $1 AND redirect_uri = $2",
		s.client, testAppRedirect).Scan(&stored))
	assert.Equal(t, nameTries, stored)
	s.refused(t, "client_id in another case", s.appURL("", url.Values{"client_id": {}, "Client_id": {s.client}}))
}

// TestMultipartTokenRequest: the token endpoint reads no multipart body, for
// no client and no grant; a code sent that way is not used up.
func TestMultipartTokenRequest(t *testing.T) {
	s := newLoginStand(t)
	res, err := oauth.NewAppClientHandler(s.p).RotateOIDCSecret(admin(t, s.fx), connect.NewRequest(&werbotv1.RotateOIDCSecretRequest{ResourceId: s.site.String()}))
	require.NoError(t, err)
	secret := res.Msg.GetClientSecret()
	cliCode, cliVerifier := login(t, s.stand, s.fx.MemberID)
	verifier, challenge := pkce()
	id := s.start(t, url.Values{"code_challenge": {challenge}})
	redirect, err := s.approve(t, browserOf(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	_, loc := s.follow(t, redirect)
	exchange := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {"x"},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"}}
	cliExchange := exchange.Clone()
	cliExchange.Set("client_id", oauth.ClientCLI)

	for name, c := range map[string]struct {
		fields         url.Values
		client, secret string
	}{
		"werbot-cli, code": {url.Values{"grant_type": {"authorization_code"}, "client_id": {oauth.ClientCLI}, "code": {cliCode},
			"code_verifier": {cliVerifier}, "redirect_uri": {testRedirect}}, "", ""},
		"werbot-cli, exchange": {cliExchange, "", ""},
		"application, code": {url.Values{"grant_type": {"authorization_code"}, "code": loc.Query()["code"],
			"code_verifier": {verifier}, "redirect_uri": {testAppRedirect}}, s.client, secret},
		"application, exchange": {exchange, s.client, secret},
	} {
		tr, description := postMultipart(t, s.srv.URL, c.fields, c.client, c.secret)
		assert.Equal(t, http.StatusBadRequest, tr.Status, name)
		assert.Equal(t, []string{"invalid_request", "grant_type missing"}, []string{tr.Error, description}, name)
		assert.True(t, tr.AccessToken+tr.IDToken+tr.RefreshToken == "", "%s: a token", name)
	}
	assert.Equal(t, "code", s.state(t, id), "the application's code is not used up")
	assert.Equal(t, http.StatusOK, exchangeCode(t, s.srv, cliCode, cliVerifier, testRedirect).Status, "the same code in a plain form")
}
