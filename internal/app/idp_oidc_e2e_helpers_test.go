package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	httphelper "github.com/zitadel/oidc/v3/pkg/http"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// oidcHost is the address of the oidcApp behind the gateway.
const oidcHost = "argo." + e2eAppsDomain

// oidcApp is an application that signs its users in through Werbot with a
// standard OIDC client: /login starts a login, /auth/callback (the path of
// the preset argocd) finishes it, any other page answers "ok".
type oidcApp struct {
	*httptest.Server
	stack    *appsStack
	id       uuid.UUID // the site
	clientID string

	mu  sync.Mutex
	rp  rp.RelyingParty
	got appLogin
}

// appLogin is what the application has after a login: the tokens and the
// answer of userinfo, or why there are none.
type appLogin struct {
	idToken, accessToken, refreshToken string
	userinfo                           map[string]any
	refused                            string
}

// startOIDCApp runs the application as the site "argo" with the preset argocd
// and the role rules, bound to alice, and gives it its client as an
// administrator does.
func (a *appsStack) startOIDCApp(t *testing.T, rules ...*sitev1.RoleRule) *oidcApp {
	t.Helper()
	o := &oidcApp{stack: a}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		rp.AuthURLHandler(uuid.NewString, o.client(), rp.WithURLParam("nonce", "n-e2e"))(w, r)
	})
	mux.HandleFunc("/auth/callback", func(w http.ResponseWriter, r *http.Request) {
		rp.CodeExchangeHandler(rp.UserinfoCallback(o.signedIn), o.client())(w, r)
	})
	o.Server = httptest.NewServer(mux)
	t.Cleanup(o.Close)
	o.id = a.addSite(t, "argo", &sitev1.Config{Upstream: o.URL, Preset: "argocd", RoleRules: rules})
	res, err := werbotv1connect.NewAppServiceClient(a.web, a.url).SetOIDCClient(context.Background(),
		connect.NewRequest(&werbotv1.SetOIDCClientRequest{ResourceId: o.id.String()}))
	require.NoError(t, err)
	o.clientID = res.Msg.GetClient().GetClientId()
	o.configure(t, res.Msg.GetClientSecret())
	return o
}

// configure gives the application its client with secret. It finds the
// endpoints and the keys through discovery.
func (o *oidcApp) configure(t *testing.T, secret string) {
	t.Helper()
	cookies := httphelper.NewCookieHandler([]byte(strings.Repeat("h", 32)), []byte(strings.Repeat("e", 32)))
	p, err := rp.NewRelyingPartyOIDC(context.Background(), o.stack.url, o.clientID, secret, "https://"+oidcHost+"/auth/callback",
		[]string{"openid", "email", "profile", "groups"}, rp.WithPKCE(cookies), rp.WithSigningAlgsFromDiscovery(),
		rp.WithVerifierOpts(rp.WithNonce(func(context.Context) string { return "n-e2e" })),
		rp.WithErrorHandler(func(w http.ResponseWriter, _ *http.Request, code, _, _ string) { o.refuse(w, code) }),
		rp.WithUnauthorizedHandler(func(w http.ResponseWriter, _ *http.Request, why, _ string) { o.refuse(w, why) }))
	require.NoError(t, err)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rp = p
}

func (o *oidcApp) client() rp.RelyingParty {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.rp
}

// signedIn runs once the client library has verified the ID token.
func (o *oidcApp) signedIn(_ http.ResponseWriter, _ *http.Request, t *oidc.Tokens[*oidc.IDTokenClaims], _ string, _ rp.RelyingParty, info *oidc.UserInfo) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = appLogin{idToken: t.IDToken, accessToken: t.AccessToken, refreshToken: t.RefreshToken, userinfo: info.Claims}
}

func (o *oidcApp) refuse(w http.ResponseWriter, why string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = appLogin{refused: why}
	w.WriteHeader(http.StatusUnauthorized)
}

// begin starts a login at the application and returns the id of the request
// that Werbot's login page gets.
func (o *oidcApp) begin(t *testing.T, b *http.Client) string {
	t.Helper()
	page := location(t, b, location(t, b, "https://"+oidcHost+"/login").String())
	require.Equal(t, "/apps/authorize", page.Path)
	return page.Query().Get("id")
}

// approve is that login page: the address it sends the browser b to.
func (o *oidcApp) approve(t *testing.T, b *http.Client, id string) (*url.URL, error) {
	t.Helper()
	res, err := werbotv1connect.NewOAuthConsentServiceClient(b, o.stack.url).ApproveAppAuthRequest(context.Background(),
		connect.NewRequest(&werbotv1.ApproveAppAuthRequestRequest{Id: id}))
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(res.Msg.GetRedirectUrl())
	require.NoError(t, err)
	return u, nil
}

// callback is a login of b up to the address at the application that Werbot
// sends the browser to, with the code.
func (o *oidcApp) callback(t *testing.T, b *http.Client) string {
	t.Helper()
	u, err := o.approve(t, b, o.begin(t, b))
	require.NoError(t, err)
	return location(t, b, u.String()).String()
}

// land opens the application's callback in b and returns what the
// application has then.
func (o *oidcApp) land(t *testing.T, b *http.Client, callback string, h http.Header) appLogin {
	t.Helper()
	o.mu.Lock()
	o.got = appLogin{refused: "the callback did not reach the application"}
	o.mu.Unlock()
	do(t, b, http.MethodGet, callback, h)
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.got
}

// signIn is a whole login of b that succeeds.
func (o *oidcApp) signIn(t *testing.T, b *http.Client) appLogin {
	t.Helper()
	got := o.land(t, b, o.callback(t, b), nil)
	require.Empty(t, got.refused)
	return got
}

// rotate gives the client a new secret, which the application does not know yet.
func (o *oidcApp) rotate(t *testing.T) string {
	t.Helper()
	res, err := werbotv1connect.NewAppServiceClient(o.stack.web, o.stack.url).RotateOIDCSecret(context.Background(),
		connect.NewRequest(&werbotv1.RotateOIDCSecretRequest{ResourceId: o.id.String()}))
	require.NoError(t, err)
	return res.Msg.GetClientSecret()
}

// userinfoRefused is why Werbot refuses userinfo for got's access token now.
func (o *oidcApp) userinfoRefused(got appLogin) error {
	_, err := rp.Userinfo[*oidc.UserInfo](context.Background(), got.accessToken, "Bearer", got.userinfo["sub"].(string), o.client())
	return err
}

// around is a browser of login, signed in to Werbot, that reaches the
// application without the gateway: the gateway would stop a person without
// access before the application, and here the answers of Werbot are tested.
func (o *oidcApp) around(t *testing.T, login string) *http.Client {
	t.Helper()
	b, _ := jarClient(t, aroundGateway(o.Listener.Addr().String()))
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	_, err := werbotv1connect.NewAuthServiceClient(b, o.stack.url).Login(context.Background(),
		connect.NewRequest(&werbotv1.LoginRequest{Email: login + "@example.com", Password: ownerPassword}))
	require.NoError(t, err)
	return b
}

// aroundGateway sends the requests for an application to its own address.
type aroundGateway string

func (g aroundGateway) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Host, "."+e2eAppsDomain) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = "http", string(g)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// location is where the answer to GET u redirects b.
func location(t *testing.T, b *http.Client, u string) *url.URL {
	t.Helper()
	res := do(t, b, http.MethodGet, u, nil)
	require.Equal(t, http.StatusFound, res.StatusCode)
	loc, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	return loc
}

// cookies is the Cookie header of b for the application.
func (o *oidcApp) cookies(b *http.Client) http.Header {
	r := &http.Request{Header: http.Header{}}
	for _, c := range b.Jar.Cookies(&url.URL{Scheme: "https", Host: oidcHost, Path: "/"}) {
		r.AddCookie(c)
	}
	return r.Header
}

// logged moves a to a second server on its database and a second gateway
// instance that enrolls there; both write a debug log to logs.
func (a *appsStack) logged(t *testing.T, logs io.Writer) {
	t.Helper()
	// the second server has another address: without this it waits for an operator to confirm it
	_, err := a.sys.Exec(t.Context(), "UPDATE installation SET bound_to = NULL, stopped = NULL")
	require.NoError(t, err)
	run := func(role string, vars map[string]string) {
		vars["WERBOT_LOG_LEVEL"] = "debug"
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- RunWithOptions(ctx, []string{role}, env(vars), logs, Options{}) }()
		t.Cleanup(func() {
			cancel()
			select {
			case err := <-done:
				assert.NoError(t, err)
			case <-time.After(15 * time.Second):
				t.Errorf("%s did not stop within 15s", role)
			}
		})
	}
	addr, internal, https := freeAddr(t), freeAddr(t), freeAddr(t)
	a.url, a.fronts = "http://"+addr, []string{https}
	run("server", map[string]string{
		"WERBOT_DATABASE_URL": a.pool.Config().ConnString(), "WERBOT_HTTP_ADDR": addr, "WERBOT_PUBLIC_URL": a.url,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(),
		"WERBOT_ENV": "development", "WERBOT_INTERNAL_ADDR": internal, "WERBOT_INTERNAL_URL": "https://" + internal,
	})
	replica{api: a.url}.healthy(t)
	run("gateway", map[string]string{
		"WERBOT_GATEWAY_SERVER_URL": a.url, "WERBOT_GATEWAY_JOIN_TOKEN": a.newJoinToken(t), "WERBOT_GATEWAY_DATA_DIR": t.TempDir(),
		"WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0", "WERBOT_GATEWAY_HTTPS_ADDR": https,
		"WERBOT_GATEWAY_NAME": "apps-logged", "WERBOT_GATEWAY_DRAIN_TIMEOUT": "1s",
	})
}
