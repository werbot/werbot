package oauth_test

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// tokenUsers is the server's identity.Service, or the error Membership gives.
type tokenUsers struct {
	*identity.Service
	err error
}

func (u *tokenUsers) Membership(ctx context.Context, orgID, userID uuid.UUID) (string, error) {
	if u.err != nil {
		return "", u.err
	}
	return u.Service.Membership(ctx, orgID, userID)
}

// tokenApps is loginApps that also tells an application about its users:
// their stored email, name and teams, and extra. Like the server's adapter it
// answers for a disabled member too; a removed one is ErrNotFound.
type tokenApps struct {
	*loginApps
	users *tokenUsers
	extra map[string]any
	err   error        // of Claims, instead of an answer
	asked []accessCall // Claims calls, without an address
}

func (a *tokenApps) Claims(ctx context.Context, orgID, userID, resourceID uuid.UUID) (map[string]any, error) {
	a.mu.Lock()
	a.asked = append(a.asked, accessCall{org: orgID, user: userID, resource: resourceID})
	a.mu.Unlock()
	if a.err != nil {
		return nil, a.err
	}
	c, err := a.users.UserClaims(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	claims := map[string]any{"email": c.Email, "name": c.Name, "groups": c.Groups}
	maps.Copy(claims, a.extra)
	return claims, nil
}

// Access hides that of oauth.Apps in both embedded types.
func (a *tokenApps) Access(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr) error {
	return a.loginApps.Access(ctx, orgID, userID, resourceID, ip)
}

// tokenStand is a loginStand whose provider asks identity.Service about its
// members, as the server does. secret is the secret of client.
type tokenStand struct {
	loginStand
	about  *tokenApps
	secret string
}

func newTokenStand(t *testing.T) tokenStand {
	t.Helper()
	s := tokenStand{loginStand: newLoginStand(t)}
	users := &tokenUsers{Service: identity.New(s.app, &dbtest.Mails{}, identity.Config{WebURL: testWebURL, Box: testBox(t), Keys: appKeys(t, s.app)})}
	s.about = &tokenApps{loginApps: s.apps, users: users}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	issuer := "http://" + ln.Addr().String()
	s.resource = issuer + "/mcp"
	s.p, err = oauth.New(s.app, s.keys, users, s.agents, oauth.Config{Issuer: issuer, WebURL: testWebURL,
		MCPResource: s.resource, Clients: s.doc.resolver(s.app), Apps: s.about, AppKeys: appKeys(t, s.app)})
	require.NoError(t, err)
	s.srv = &httptest.Server{Listener: ln, Config: &http.Server{Handler: clientip.Middleware(nil)(s.p.Handler())}} //nolint:gosec // test server
	s.srv.Start()
	t.Cleanup(s.srv.Close)
	s.secret = s.rotateSecret(t, s.fx, s.site)
	return s
}

// rotateSecret gives the client of resource a new secret as the admin of fx.
func (s tokenStand) rotateSecret(t *testing.T, fx dbtest.Fixture, resource uuid.UUID) string {
	t.Helper()
	res, err := oauth.NewAppClientHandler(s.p).RotateOIDCSecret(admin(t, fx),
		connect.NewRequest(&werbotv1.RotateOIDCSecretRequest{ResourceId: resource.String()}))
	require.NoError(t, err)
	return res.Msg.GetClientSecret()
}

// otherClient makes the application and the client of another organization.
func (s tokenStand) otherClient(t *testing.T) (client, secret string) {
	t.Helper()
	fx := dbtest.Seed(t, s.pool)
	s.apps.byID[fx.ResourceID] = fakeApp{org: fx.OrgID, app: oauth.App{Origin: "https://wiki.apps.example.test", RedirectPath: "/"}}
	return s.setClient(t, fx, fx.ResourceID, true), s.rotateSecret(t, fx, fx.ResourceID)
}

// code signs the member in and returns the code the application got, its
// verifier ("" with noPKCE) and the request.
func (s tokenStand) code(t *testing.T, extra url.Values) (code, verifier string, id uuid.UUID) {
	t.Helper()
	verifier, challenge := pkce()
	params := url.Values{"code_challenge": {challenge}}
	maps.Copy(params, extra)
	if len(params["code_challenge"]) == 0 {
		verifier = ""
	}
	id = s.start(t, params)
	redirect, err := s.approve(t, cookieAs(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	_, loc := s.follow(t, redirect)
	require.Empty(t, loc.Query().Get("error"))
	code = loc.Query().Get("code")
	require.True(t, code != "", "a code")
	return code, verifier, id
}

// form is the code exchange of the client with its secret in the form.
func (s tokenStand) form(code, verifier string) url.Values {
	f := url.Values{"grant_type": {"authorization_code"}, "client_id": {s.client}, "client_secret": {s.secret},
		"code": {code}, "redirect_uri": {testAppRedirect}}
	if verifier != "" {
		f.Set("code_verifier", verifier)
	}
	return f
}

// appTokens is the answer to an application's token request.
type appTokens struct {
	tokenResponse
	Scope       string `json:"scope"`
	Description string `json:"error_description"`
}

// post sends form to /oauth/token.
func (s tokenStand) post(t *testing.T, form url.Values) (r appTokens) {
	t.Helper()
	r.Status = postJSON(t, s.srv.URL+"/oauth/token", form, &r)
	return r
}

// signIn is a whole login of the member: the tokens of the application.
func (s tokenStand) signIn(t *testing.T) appTokens {
	t.Helper()
	code, verifier, _ := s.code(t, nil)
	r := s.post(t, s.form(code, verifier))
	require.Equal(t, http.StatusOK, r.Status, r.Error)
	return r
}

// requireRefused asserts a refused token request: status, error and no token.
func requireRefused(t *testing.T, r appTokens, status int, code, msg string) {
	t.Helper()
	require.Equal(t, code, r.Error, msg)
	require.Equal(t, status, r.Status, msg)
	require.True(t, r.AccessToken+r.IDToken+r.RefreshToken == "", "%s: a refusal carries a token", msg)
}

// userinfo asks /oauth/userinfo with token as the Bearer.
func (s tokenStand) userinfo(t *testing.T, token string) (status int, challenge string, body map[string]any) {
	t.Helper()
	res := s.send(t, http.MethodGet, "/oauth/userinfo", nil, "Bearer "+token)
	defer func() { _ = res.Body.Close() }()
	require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
	return res.StatusCode, res.Header.Get("WWW-Authenticate"), body
}

// send makes a request with form and the Authorization header authz.
func (s tokenStand) send(t *testing.T, method, path string, form url.Values, authz string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, s.srv.URL+path, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Authorization", authz)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return res
}

// basic is the Authorization header of a client.
func basic(client, secret string) string {
	r := &http.Request{Header: http.Header{}}
	r.SetBasicAuth(client, secret)
	return r.Header.Get("Authorization")
}

// disable disables the member of s; on false enables it again.
func (s tokenStand) disable(t *testing.T, on bool) {
	t.Helper()
	exec(t, s.stand, `UPDATE membership SET disabled_at = CASE WHEN $2 THEN now() END, disabled_reason = CASE WHEN $2 THEN 'scim' END
		WHERE user_id = $1`, s.fx.MemberID, on)
}

// removeMember ends the membership of s's member.
func (s tokenStand) removeMember(t *testing.T) {
	t.Helper()
	exec(t, s.stand, "DELETE FROM membership WHERE user_id = $1", s.fx.MemberID)
}
