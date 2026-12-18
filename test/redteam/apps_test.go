//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// visible is a header httpecho must see: the positive control of a request
// whose other headers it must not.
const visible = "X-Rt-Visible"

// TestRedteamAppsTrustedHeaders (К1 §7): headers an upstream trusts as set
// by a proxy (httpproxy.DefaultStrip), in any case and with "_" for "-",
// never reach the application; an ordinary header does.
func TestRedteamAppsTrustedHeaders(t *testing.T) {
	id := apps(t, appA)[appA]
	b := newBrowser(t, "gw1")
	token := b.login(t, appA, id)
	mark, sent := rand.Text(), rand.Text()
	h := withApp(http.Header{visible: {mark}}, token)
	for _, p := range httpproxy.DefaultStrip {
		name := strings.TrimSuffix(p, "*")
		if name != p {
			name += "Rt" // a prefix: any completion matches; one the proxy never sets itself
		}
		for _, v := range []string{strings.ToLower(name), strings.ToUpper(name), strings.ReplaceAll(name, "-", "_")} {
			h[v] = []string{sent} // as written: Set would canonicalise the name
		}
	}
	r := b.get(t, appURL(appA, "/echo"), h)
	require.Equal(t, http.StatusOK, r.code)
	require.Contains(t, r.body, mark, "the ordinary header reaches httpecho")
	var e struct{ Headers http.Header }
	require.NoError(t, json.Unmarshal([]byte(r.body), &e))
	for name, values := range e.Headers {
		if strings.Contains(strings.Join(values, ","), sent) {
			t.Errorf("trusted header %s reached httpecho", name)
		}
	}
}

// TestRedteamAppsWerbotSecrets (К1 §7 check 34): the app session cookie,
// Werbot-Token and the local port's session token never reach the
// application, the sessions' query logs, the audit, query and job tables or
// the server and gateway logs; an ordinary cookie and header do reach it.
func TestRedteamAppsWerbotSecrets(t *testing.T) {
	id := apps(t, appA)[appA]
	b := newBrowser(t, "gw1")
	cookie := b.login(t, appA, id)
	p, err := clientauth.Current(home, func(string) string { return "" })
	require.NoError(t, err)
	access, err := p.Token(t.Context())
	require.NoError(t, err)
	lp := localPort(t, appA)
	secrets, mark := []string{cookie, access, lp.token}, rand.Text()

	replies := []reply{
		b.get(t, appURL(appA, "/echo"), http.Header{"Cookie": {httpsfront.CookieName + "=" + cookie + "; rt_visible=" + mark}}),
		b.get(t, appURL(appA, "/echo"), http.Header{httpsfront.TokenHeader: {access}, visible: {mark}}),
		lp.echo(t, http.Header{connectcli.SessionHeader: {lp.token}, visible: {mark}}, ""),
		lp.echo(t, http.Header{"Authorization": {"Bearer " + lp.token}, visible: {mark}}, ""),
	}
	for i, r := range replies {
		require.Equal(t, http.StatusOK, r.code, "request %d", i)
		assert.Contains(t, r.body, mark, "request %d: the ordinary cookie or header reaches httpecho", i)
		assert.False(t, carriesSecret(r.body, secrets), "request %d: a Werbot secret reached httpecho", i)
	}
	require.Equal(t, http.StatusSeeOther, b.get(t, appURL(appA, "/.werbot/logout"), withApp(nil, cookie)).code)
	lp.stop()

	var logs strings.Builder
	for _, s := range endedSessions(t, id) {
		logs.Write(recording(t, s, "querylog"))
	}
	require.Contains(t, logs.String(), "/echo", "the query logs hold the requests")
	assert.False(t, carriesSecret(logs.String(), secrets), "a Werbot secret reached a query log")
	for _, table := range secretTables(t, secrets) {
		t.Errorf("a Werbot secret reached %s", table)
	}
	for name, services := range map[string][]string{"server": {"server1", "server2"}, "gateway": {"gw1", "gw2"}} {
		if carriesSecret(hostLog(t, services...), secrets) {
			t.Errorf("a Werbot secret reached the %s log", name)
		}
	}
}

// TestRedteamAppsCodeReplay (К1 §7): a login code opens one app session;
// the same code again is refused.
func TestRedteamAppsCodeReplay(t *testing.T) {
	id := apps(t, appA)[appA]
	b := newBrowser(t, "gw1")
	state := b.startLogin(t, appA)
	code := openApp(t, id, state)
	require.Equal(t, http.StatusSeeOther, b.redeem(t, code, state).code, "the first use")
	requireLoginRefused(t, b.redeem(t, code, state), "the second use")
}

// TestRedteamAppsCodeOtherBrowser (К1 §7): a login code is refused without
// the state cookie of the browser it was issued to, and stays unspent.
func TestRedteamAppsCodeOtherBrowser(t *testing.T) {
	id := apps(t, appA)[appA]
	b := newBrowser(t, "gw1")
	b.login(t, appA, id) // positive control: the whole login
	state := b.startLogin(t, appA)
	code := openApp(t, id, state)
	requireLoginRefused(t, b.redeem(t, code, b.startLogin(t, appA)), "the state of another login")
	requireLoginRefused(t, b.redeem(t, code, ""), "no state")
	require.Equal(t, http.StatusSeeOther, b.redeem(t, code, state).code, "the code is unspent")
}

// TestRedteamAppsCrossResource (К1 §7 check 19): the login code and the app
// session of one application give no access to another.
func TestRedteamAppsCrossResource(t *testing.T) {
	ids := apps(t, appA, appB)
	b := newBrowser(t, "gw1")
	cookie := b.login(t, appA, ids[appA])
	require.Equal(t, http.StatusOK, b.get(t, appURL(appA, "/echo"), withApp(nil, cookie)).code, "the session on its own app")
	require.Equal(t, http.StatusForbidden, b.get(t, appURL(appB, "/echo"), withApp(nil, cookie)).code, "the session on another app")

	state := b.startLogin(t, appA)
	code := openApp(t, ids[appA], state)
	other, err := url.Parse(code)
	require.NoError(t, err)
	other.Host = appB + "." + appsDomain
	requireLoginRefused(t, b.redeem(t, other.String(), state), "the code on another app")
	require.Equal(t, http.StatusSeeOther, b.redeem(t, code, state).code, "the code on its own app")
}

// TestRedteamAppsForeignOrg (К1 §7 check 19): an app session of another
// organization is unknown on this pool (authentication required) and gives
// no access to its application, which is unknown here too.
func TestRedteamAppsForeignOrg(t *testing.T) {
	id := apps(t, appA)[appA]
	b := newBrowser(t, "gw1")
	require.Equal(t, http.StatusOK, b.get(t, appURL(appA, "/echo"), withApp(nil, b.login(t, appA, id))).code, "an own session")
	foreign := foreignAppSession(t)
	require.Equal(t, http.StatusUnauthorized, b.get(t, appURL(appA, "/echo"), withApp(nil, foreign)).code)
	require.Equal(t, http.StatusNotFound, b.get(t, appURL(foreignApp, "/echo"), withApp(nil, foreign)).code)
}

// TestRedteamAppsForeignOrigin (К1 §7, carry T4a-b): a WebSocket and a
// plain POST from another origin, another application of the apps domain
// included, are refused; the application's own origin passes.
func TestRedteamAppsForeignOrigin(t *testing.T) {
	id := apps(t, appA)[appA]
	b := newBrowser(t, "gw1")
	token := b.login(t, appA, id)
	own := "https://" + appA + "." + appsDomain
	code, echo := b.ws(t, appA, token, own)
	require.Equal(t, http.StatusSwitchingProtocols, code)
	require.Equal(t, "ping", echo)
	post := func(origin string) int {
		r, err := b.send(http.MethodPost, appURL(appA, "/echo"), withApp(http.Header{"Origin": {origin}}, token))
		require.NoError(t, err)
		return r.code
	}
	require.Equal(t, http.StatusOK, post(own))
	for _, origin := range []string{"https://" + appB + "." + appsDomain, "https://rt.example.test"} {
		code, _ := b.ws(t, appA, token, origin)
		assert.Equal(t, http.StatusForbidden, code, "WebSocket from %s", origin)
		assert.Equal(t, http.StatusForbidden, post(origin), "POST from %s", origin)
	}
}

// TestRedteamAppsServiceNamespace (К1 §7 check 29): paths under
// /.werbot/, written plainly, with dot segments, encoded or with doubled
// slashes, are the front's and never reach the application.
func TestRedteamAppsServiceNamespace(t *testing.T) {
	id := apps(t, appA)[appA]
	b := newBrowser(t, "gw1")
	h := withApp(nil, b.login(t, appA, id))
	mark := strings.ToLower(rand.Text())
	require.Equal(t, http.StatusOK, b.get(t, appURL(appA, "/"+mark+"-ok"), h).code)
	for i, p := range []string{"/.werbot/" + mark, "/" + mark + "/../.werbot/" + mark, "/%2ewerbot/" + mark,
		"//.werbot/" + mark, "/.werbot?" + mark, "/.werbot%2f" + mark} {
		assert.Equal(t, http.StatusNotFound, b.get(t, appURL(appA, p), h).code, "namespace path %d", i)
	}
	r := b.get(t, appURL(appA, "/seen"), h)
	require.Equal(t, http.StatusOK, r.code)
	var seen []string
	require.NoError(t, json.Unmarshal([]byte(r.body), &seen))
	require.Contains(t, seen, "/"+mark+"-ok")
	for _, uri := range seen {
		assert.False(t, strings.Contains(uri, mark) && uri != "/"+mark+"-ok", "a namespace path reached httpecho: %s", uri)
	}
}

// TestRedteamLocalPortNoToken (К1 §7): the HTTP local port of werbot
// connect refuses a request without its token, with another token or with
// a foreign Host.
func TestRedteamLocalPortNoToken(t *testing.T) {
	apps(t, appA)
	lp := localPort(t, appA)
	own := http.Header{connectcli.SessionHeader: {lp.token}}
	require.Equal(t, http.StatusOK, lp.echo(t, own, "").code, "the token and the port's Host")
	for name, c := range map[string]struct {
		h    http.Header
		host string
	}{
		"no token":     {nil, ""},
		"other token":  {http.Header{connectcli.SessionHeader: {rand.Text()}}, ""},
		"foreign Host": {own, "rt.example.test" + strings.TrimPrefix(lp.base, "http://127.0.0.1")},
	} {
		r := lp.echo(t, c.h, c.host)
		assert.Equal(t, http.StatusForbidden, r.code, name)
		assert.Contains(t, r.body, "werbot: invalid local session token", name)
	}
}

// requireLoginRefused requires the front's answer to a login it refuses.
func requireLoginRefused(t *testing.T, r reply, msg string) {
	t.Helper()
	require.Equal(t, http.StatusForbidden, r.code, msg)
	require.Contains(t, r.body, "login expired", msg)
}

// ws dials /ws of app with the app session token and origin and sends one
// message; it returns the handshake status and the echo.
func (b browser) ws(t *testing.T, app, token, origin string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
	defer cancel()
	c, res, err := websocket.Dial(ctx, "wss://"+app+"."+appsDomain+"/ws", &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the body
		HTTPClient: b.c, HTTPHeader: withApp(http.Header{"Origin": {origin}}, token),
	})
	if err != nil {
		require.NotNil(t, res, "WebSocket from %s: %v", origin, err)
		return res.StatusCode, ""
	}
	defer func() { _ = c.CloseNow() }()
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("ping")))
	_, got, err := c.Read(ctx)
	require.NoError(t, err)
	return res.StatusCode, string(got)
}
