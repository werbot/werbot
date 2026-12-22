//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/wildcard"
)

// Werbot as identity provider (stage К3). The tests play the application and
// the cloud console: both talk to the server only, and no gateway takes part.
const (
	oidcAppName = "rt-idp-app"
	oidcState   = "redteam"
	// foreignDomain is the apps domain of the other organization.
	foreignDomain = "apps-foreign.redteam.test"
	// The service provider of the console: data, nothing ever dials it.
	consoleSP  = "https://sp.example.test/metadata"
	consoleACS = "https://sp.example.test/acs"
)

// oidcApp is an application with an OIDC client. The secret, and the codes and
// tokens of its sign-ins, are never printed.
type oidcApp struct {
	api                                  cluster.API // alice in the organization of the application
	id                                   uuid.UUID
	clientID, secret, redirect, verifier string
}

// newOIDCApp is an application of the stand's organization that alice may open.
func newOIDCApp(t *testing.T) oidcApp {
	t.Helper()
	apps(t) // the apps domain gives the application its address
	return withClient(t, st.Edge, addApp(t, oidcAppName, &sitev1.Config{Upstream: appUpstream}), appsDomain)
}

// withClient creates the OIDC client of the site oidcAppName, id, under domain.
func withClient(t *testing.T, api cluster.API, id uuid.UUID, domain string) oidcApp {
	t.Helper()
	a := oidcApp{api: api, id: id, redirect: "https://" + oidcAppName + "." + domain + "/callback", verifier: rand.Text() + rand.Text()}
	res, err := appService(api).SetOIDCClient(t.Context(), connect.NewRequest(&werbotv1.SetOIDCClientRequest{
		ResourceId: id.String(), RedirectUris: []string{a.redirect},
	}))
	require.NoError(t, err)
	a.clientID, a.secret = res.Msg.GetClient().GetClientId(), res.Msg.GetClientSecret()
	require.True(t, a.secret != "", "the new client has a secret")
	return a
}

// newForeignOIDCApp is newOIDCApp in another organization, which alice owns
// too. Cleanup deletes the organization with everything of it.
func newForeignOIDCApp(t *testing.T) oidcApp {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	cookie := rand.Text()
	hash := sha256.Sum256([]byte(cookie))
	var org uuid.UUID
	require.NoError(t, st.DB.QueryRow(ctx, `WITH o AS (INSERT INTO organization (name) VALUES ('rt-idp-foreign') RETURNING id),
		s AS (INSERT INTO org_setting (org_id) SELECT id FROM o),
		m AS (INSERT INTO membership (org_id, user_id, role) SELECT id, $1, 'owner' FROM o)
		INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		SELECT $2, $1, id, now() + interval '1 hour' FROM o RETURNING org_id`, st.AliceID, hash[:]).Scan(&org))
	t.Cleanup(func() {
		_, err := st.DB.Exec(ctx, `DELETE FROM organization WHERE id = $1`, org)
		assert.NoError(t, err)
	})
	api := st.NewAPI(st.Edge.BaseURL, cookie)

	pool, err := api.Gateways.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "pool-idp"}))
	require.NoError(t, err)
	certPEM, keyPEM, err := wildcard.Pair(foreignDomain, time.Now())
	require.NoError(t, err)
	_, err = api.Gateways.SetAppsDomain(ctx, connect.NewRequest(&werbotv1.SetAppsDomainRequest{
		GatewayId: pool.Msg.GetGateway().GetId(), Domain: foreignDomain, CertPem: string(certPEM), KeyPem: string(keyPEM),
	}))
	require.NoError(t, err)
	id := addBound(t, api, &werbotv1.CreateResourceRequest{Name: oidcAppName, Type: "site", GatewayId: pool.Msg.GetGateway().GetId()},
		&sitev1.Config{Upstream: appUpstream})
	return withClient(t, api, id, foreignDomain)
}

// appService is AppService with the session of api.
func appService(api cluster.API) werbotv1connect.AppServiceClient {
	return werbotv1connect.NewAppServiceClient(api.HTTP, api.BaseURL)
}

// visit is a GET of path of the server in the browser of api, which follows no
// redirect. The query may hold the proof of a sign-in: a failure names the
// path only.
func visit(t *testing.T, api cluster.API, path string) reply {
	t.Helper()
	b := browser{c: &http.Client{Transport: api.HTTP.Transport, Jar: api.HTTP.Jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	r, err := b.send(http.MethodGet, api.BaseURL+path, nil)
	if failed, ok := errors.AsType[*url.Error](err); ok {
		err = failed.Err // without the address
	}
	bare, _, _ := strings.Cut(path, "?")
	require.NoError(t, err, "GET %s", bare)
	return r
}

// redirectOf is where r redirects the browser; the address may hold a code.
func redirectOf(t *testing.T, r reply) *url.URL {
	t.Helper()
	require.NotEmpty(t, r.header.Get("Location"), "the answer %d is a redirect", r.code)
	return parsed(t, r.header.Get("Location"))
}

// parsed is the address raw; the error of the parser would repeat it.
func parsed(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.True(t, err == nil, "the redirect address cannot be read")
	return u
}

// authorize asks for a sign-in that ends at redirect.
func (a oidcApp) authorize(t *testing.T, redirect, scope string) reply {
	t.Helper()
	sum := sha256.Sum256([]byte(a.verifier))
	return visit(t, a.api, "/oauth/authorize?"+url.Values{
		"client_id": {a.clientID}, "response_type": {"code"}, "scope": {scope}, "redirect_uri": {redirect}, "state": {oidcState},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}.Encode())
}

// begin starts a sign-in and returns the id that Werbot's login page gets.
func (a oidcApp) begin(t *testing.T, scope string) string {
	t.Helper()
	page := redirectOf(t, a.authorize(t, a.redirect, scope))
	require.Equal(t, "/apps/authorize", page.Path, "a registered address leads to the login page")
	return page.Query().Get("id")
}

// approve is that login page for the person of api: the address it sends the
// browser to.
func approve(t *testing.T, api cluster.API, id string) *url.URL {
	t.Helper()
	res, err := api.OAuthConsent.ApproveAppAuthRequest(t.Context(), connect.NewRequest(&werbotv1.ApproveAppAuthRequestRequest{Id: id}))
	require.NoError(t, err)
	return parsed(t, res.Msg.GetRedirectUrl())
}

// code is a sign-in of alice up to the code the application receives.
func (a oidcApp) code(t *testing.T, scope string) string {
	t.Helper()
	back := redirectOf(t, visit(t, a.api, approve(t, a.api, a.begin(t, scope)).RequestURI()))
	q := back.Query()
	require.Equal(t, a.redirect, address(back))
	require.Equal(t, oidcState, q.Get("state"))
	require.True(t, q.Get("code") != "", "alice's sign-in gives the application a code")
	return q.Get("code")
}

// address is u without its query.
func address(u *url.URL) string { return u.Scheme + "://" + u.Host + u.Path }

// exchange is the application's server at the token endpoint with code and
// secret: the status and the fields of the answer, which may hold tokens.
func (a oidcApp) exchange(t *testing.T, code, secret string) (int, map[string]any) {
	t.Helper()
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {a.redirect}, "code_verifier": {a.verifier}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.api.BaseURL+"/oauth/token", strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(a.clientID, secret)
	r, err := do(&http.Client{Timeout: reqTimeout}, req)
	require.NoError(t, err)
	var answer map[string]any
	require.NoError(t, json.Unmarshal([]byte(r.body), &answer), "the token endpoint answers %d with JSON", r.code)
	return r.code, answer
}

// addBound creates the resource req with config as api, binds alice to it and
// deletes it in Cleanup.
func addBound(t *testing.T, api cluster.API, req *werbotv1.CreateResourceRequest, config proto.Message) uuid.UUID {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	var err error
	req.Config, err = anypb.New(config)
	require.NoError(t, err)
	res, err := api.Resources.CreateResource(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	t.Cleanup(func() {
		_, err := api.Resources.DeleteResource(ctx, connect.NewRequest(&werbotv1.DeleteResourceRequest{Id: id}))
		assert.NoError(t, err)
	})
	_, err = api.Access.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: st.AliceID.String(), ResourceId: id,
	}))
	require.NoError(t, err)
	return uuid.MustParse(id)
}

// newConsole is a gcp_console of the fake service provider that alice may open.
func newConsole(t *testing.T) uuid.UUID {
	t.Helper()
	begin(t)
	return addBound(t, st.Edge, &werbotv1.CreateResourceRequest{Name: "rt-idp-console", Type: "gcp_console"},
		&gcpconsolev1.Config{SpEntityId: consoleSP, AcsUrl: consoleACS})
}

// openConsole signs the person of api in to the console id; the form it
// returns carries the signed assertion.
func openConsole(t *testing.T, api cluster.API, id uuid.UUID, inResponseTo, relayState string) (*werbotv1.ConsolePost, error) {
	t.Helper()
	res, err := appService(api).OpenConsole(t.Context(), connect.NewRequest(&werbotv1.OpenConsoleRequest{
		ResourceId: id.String(), InResponseTo: inResponseTo, RelayState: relayState,
	}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetPost(), nil
}

// samlIDP is what an administrator gives to a service provider.
func samlIDP(t *testing.T) *werbotv1.GetSAMLIdPResponse {
	t.Helper()
	res, err := appService(st.Edge).GetSAMLIdP(t.Context(), connect.NewRequest(&werbotv1.GetSAMLIdPRequest{}))
	require.NoError(t, err)
	return res.Msg
}
