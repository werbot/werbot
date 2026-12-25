package app

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// A browser opens an application through the https front of a gateway run
// from its environment: the login through Werbot sets the app cookie, the
// upstream gets a Werbot JWT it verifies with /oauth/keys and never the
// cookie, a POST of the app's own origin passes with the upstream's own
// Origin (X-Forwarded-Host keeps the app host), a POST of another origin is
// refused, the querylog has the requests, logout ends the app session (its
// cookie then goes to the login) and the audit has the whole flow.
func TestAppsBrowserFlow(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "grafana", &sitev1.Config{Upstream: up.URL, Jwt: true, JwtClaims: []string{"email", "groups"}})
	teams := werbotv1connect.NewTeamServiceClient(a.web, a.url)
	team, err := teams.CreateTeam(context.Background(), connect.NewRequest(&werbotv1.CreateTeamRequest{Name: "ops"}))
	require.NoError(t, err)
	_, err = teams.AddTeamMember(context.Background(), connect.NewRequest(&werbotv1.AddTeamMemberRequest{
		TeamId: team.Msg.GetTeam().GetId(), UserId: a.alice}))
	require.NoError(t, err)
	b := a.browser(t, 0, nil)
	host := "grafana." + e2eAppsDomain

	res := a.login(t, b, host)
	require.Equal(t, http.StatusOK, res.StatusCode)
	cookie := appCookie(t, b, host)
	h, hits := up.seen()
	require.Equal(t, 1, hits)
	claims := verifyAssertion(t, a.url, h.Get(httpproxy.AssertionHeader))
	assert.Equal(t, "urn:werbot:resource:"+id.String(), claims["aud"])
	assert.Equal(t, a.alice, claims["sub"])
	assert.Equal(t, "alice@example.com", claims["email"])
	assert.Equal(t, []any{"ops"}, claims["groups"])
	assert.Zero(t, len(h.Values("Cookie")), "the Werbot cookie never reaches the app") // the count only: a value would be a secret

	res = do(t, b, http.MethodPost, "https://"+host+"/api/save", http.Header{"Origin": {"https://" + host}})
	require.Equal(t, http.StatusOK, res.StatusCode, "a POST of the app's own origin")
	h, hits = up.seen()
	require.Equal(t, 2, hits)
	upHost := up.Listener.Addr().String()
	assert.Equal(t, upHost, h.Get("Host"), "the upstream sees its own host")
	assert.Equal(t, "http://"+upHost, h.Get("Origin"), "the Origin matches the Host the app sees")
	assert.Equal(t, host, h.Get("X-Forwarded-Host"))
	assert.Equal(t, "https", h.Get("X-Forwarded-Proto"))
	res = do(t, b, http.MethodPost, "https://"+host+"/api/save", http.Header{"Origin": {"https://other." + e2eAppsDomain}})
	assert.Equal(t, http.StatusForbidden, res.StatusCode, "a POST of another app's origin")
	_, hits = up.seen()
	assert.Equal(t, 2, hits, "the refused POST never reaches the app")

	sid := a.lastSession(t, httpsfront.Name, id)
	res = do(t, b, http.MethodGet, "https://"+host+"/.werbot/logout", nil)
	require.Equal(t, http.StatusSeeOther, res.StatusCode)
	assert.Equal(t, a.url+"/", res.Header.Get("Location"))
	res = do(t, b, http.MethodGet, "https://"+host+"/", nil)
	assert.Equal(t, http.StatusFound, res.StatusCode, "after logout the browser goes to the login")
	a.requireEnded(t, 0, host, cookie)
	_, hits = up.seen()
	assert.Equal(t, 2, hits)

	var requests []string
	for _, l := range a.querylog(t, a.web, sid, cookie) {
		if l.Kind == "request" {
			requests = append(requests, l.Command)
		}
	}
	assert.Equal(t, []string{"GET /", "POST /api/save", "POST /api/save"}, requests)
	assert.Equal(t, 1, a.count(t, `SELECT count(*) FROM audit_event WHERE action = 'app.open' AND target_id = $1`, id.String()))
	assert.Equal(t, 1, a.count(t, `SELECT count(*) FROM audit_event WHERE action = 'app.session.end' AND data->>'reason' = 'logout'`))
	assert.Equal(t, 1, a.count(t, `SELECT count(*) FROM audit_event WHERE action = 'session.start' AND target_id = $1
		AND data->>'front' = 'https' AND data->>'kind' = 'http'`, id.String()))
	assert.Equal(t, 1, a.count(t, `SELECT count(*) FROM audit_event WHERE action = 'session.end' AND data->>'session_id' = $1`, sid.String()))
}

// appCookie is the app session cookie of b on host.
func appCookie(t *testing.T, b *http.Client, host string) string {
	t.Helper()
	for _, c := range b.Jar.Cookies(&url.URL{Scheme: "https", Host: host, Path: "/"}) {
		if c.Name == httpsfront.CookieName {
			return c.Value
		}
	}
	t.Fatal("no app cookie")
	return ""
}

// A CLI access token in Werbot-Token opens the application without a
// browser and never reaches the app; once its CLI session is revoked the
// front's check ends the session within CheckTTL and the token gets 401.
func TestAppsWerbotTokenCI(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "ci", &sitev1.Config{Upstream: up.URL})
	_, p := a.cliLogin(t, false)
	ci := a.browser(t, 0, nil)
	u := "https://ci." + e2eAppsDomain + "/build"
	withToken := http.Header{httpsfront.TokenHeader: {p.AccessToken}, "Accept": {"*/*"}}

	res := do(t, ci, http.MethodGet, u, http.Header{"Accept": {"*/*"}})
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "no token")
	assert.Equal(t, "werbot: authentication required\n", res.Body)
	require.Eventually(t, func() bool { // the binding reaches the front's snapshot after the route
		return do(t, ci, http.MethodGet, u, withToken).StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)
	h, _ := up.seen()
	assert.Zero(t, len(h.Values(httpsfront.TokenHeader)), "the access token never reaches the app") // the count only: a value would be a secret
	sid := a.lastSession(t, httpsfront.Name, id)

	br := a.stack.browser(t)
	list, err := br.sessions.ListCLISessions(context.Background(), connect.NewRequest(&werbotv1.ListCLISessionsRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetSessions(), 1)
	_, err = br.sessions.RevokeCLISession(context.Background(), connect.NewRequest(&werbotv1.RevokeCLISessionRequest{
		Id: list.Msg.GetSessions()[0].GetId()}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return do(t, ci, http.MethodGet, u, withToken).StatusCode == http.StatusUnauthorized
	}, httpsfront.CheckTTL+10*time.Second, 250*time.Millisecond, "the revoked token within CheckTTL")
	a.querylog(t, a.web, sid, p.AccessToken)
}

// A WebSocket of the app's own origin echoes through the front (the app's
// Accept sees the Origin of its own host); one of another origin is
// refused. gRPC unary and server streaming run over HTTP/2 to an h2c
// upstream.
func TestAppsWebSocketAndGRPC(t *testing.T) {
	a := startApps(t)
	up, rpc := startAppUpstream(t), startGRPCUpstream(t)
	a.addSite(t, "chat", &sitev1.Config{Upstream: up.URL, AllowWebsocket: true})
	a.addSite(t, "rpc", &sitev1.Config{Upstream: "h2c://" + rpc.Listener.Addr().String()})
	b := a.browser(t, 0, nil)
	chat, rpcHost := "chat."+e2eAppsDomain, "rpc."+e2eAppsDomain

	require.Equal(t, http.StatusOK, a.login(t, b, chat).StatusCode)
	code, echo := wsEcho(t, b, chat, "https://"+chat)
	assert.Equal(t, http.StatusSwitchingProtocols, code)
	assert.Equal(t, "ping", echo)
	code, _ = wsEcho(t, b, chat, "https://other."+e2eAppsDomain)
	assert.Equal(t, http.StatusForbidden, code, "a WebSocket of another origin")

	a.login(t, b, rpcHost)
	g := h2(t, b)
	ctx := context.Background()
	say := connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](g, "https://"+rpcHost+"/test.v1.Echo/Say", connect.WithGRPC())
	res, err := say.CallUnary(ctx, connect.NewRequest(wrapperspb.String("world")))
	require.NoError(t, err)
	assert.Equal(t, "hello world", res.Msg.GetValue())
	count := connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](g, "https://"+rpcHost+"/test.v1.Echo/Count", connect.WithGRPC())
	stream, err := count.CallServerStream(ctx, connect.NewRequest(wrapperspb.String("")))
	require.NoError(t, err)
	var got []string
	for stream.Receive() {
		got = append(got, stream.Msg().GetValue())
	}
	require.NoError(t, stream.Err())
	assert.Equal(t, []string{"one", "two", "three"}, got)
}
