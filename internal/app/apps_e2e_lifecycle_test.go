package app

import (
	"net/http"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

var localToken = regexp.MustCompile(connectcli.SessionHeader + `: (\S+)"`)

// werbot connect to a site opens an HTTP local port: its token, in
// X-Werbot-Session or as Authorization: Bearer wls_…, opens the app and
// never reaches it (the gateway strips the wls_ form even when the site
// passes Authorization on, and passes the app's own bearer token); a
// connection without it gets 403 and opens no session; the querylog has
// the request.
func TestAppsConnectLocalPort(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "api", &sitev1.Config{Upstream: up.URL, PassAuthorization: true})
	a.resourceReady(t, "api")
	port := freePort(t)
	sp, err := connectcli.ParseSpec(port + ":api")
	require.NoError(t, err)
	r := runConnect(t, connectcli.Config{Gateway: a.gwSSH, Login: "alice", Identity: a.addKeyFile(t),
		KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), Specs: []connectcli.Spec{sp}})
	require.Eventually(t, func() bool { return localToken.MatchString(r.stdout.String()) },
		10*time.Second, 10*time.Millisecond, "stderr %q", r.stderr.String())
	token := localToken.FindStringSubmatch(r.stdout.String())[1]
	u := "http://127.0.0.1:" + port + "/v1/items"
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second} // the token is checked per connection

	res := do(t, c, http.MethodGet, u, http.Header{connectcli.SessionHeader: {token}, "Authorization": {"Bearer app-own"}})
	require.Equal(t, http.StatusOK, res.StatusCode)
	h, _ := up.seen()
	assert.Zero(t, len(h.Values(connectcli.SessionHeader)), "the local token never reaches the app") // the count only: a value would be a secret
	assert.Equal(t, "Bearer app-own", h.Get("Authorization"), "pass_authorization passes the app's own token")
	res = do(t, c, http.MethodGet, u, http.Header{"Authorization": {"Bearer " + token}})
	require.Equal(t, http.StatusOK, res.StatusCode, "the local token as a bearer token")
	h, hits := up.seen()
	assert.Zero(t, len(h.Values("Authorization")), "the gateway strips the wls_ bearer token") // the count only: a value would be a secret
	res = do(t, c, http.MethodGet, u, nil)
	assert.Equal(t, http.StatusForbidden, res.StatusCode, "no local token")
	_, after := up.seen()
	assert.Equal(t, hits, after)

	sid := a.lastSession(t, "ssh", id)
	require.NoError(t, r.stop(t))
	var requests []string
	for _, l := range a.querylog(t, a.web, sid, token) {
		if l.Kind == "request" {
			requests = append(requests, l.Command)
		}
	}
	assert.Equal(t, []string{"GET /v1/items"}, requests, "one session per local connection")
	assert.Equal(t, 2, a.count(t, `SELECT count(*) FROM session WHERE resource_id = $1`, id), "the refused connection opens none")
}

// With the server down a live session goes on from the front's cache until
// its next check (CheckTTL), then answers 503; a session the front has not
// opened yet answers 503 at once.
func TestAppsServerDown(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	a.addSite(t, "grafana", &sitev1.Config{Upstream: up.URL})
	host := "grafana." + e2eAppsDomain
	live, fresh := a.browser(t, 0, nil), a.browser(t, 0, nil)
	require.Equal(t, http.StatusOK, a.login(t, live, host).StatusCode)
	next := a.signIn(t, fresh, host)

	a.server.stop()
	assert.Equal(t, http.StatusOK, do(t, live, http.MethodGet, "https://"+host+"/", nil).StatusCode, "the live session from the cache")
	res := do(t, fresh, http.MethodGet, next, nil)
	assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode, "a new session")
	assert.Equal(t, httpsfront.ErrNotReady.Error()+"\n", res.Body)
	require.Eventually(t, func() bool {
		return do(t, live, http.MethodGet, "https://"+host+"/", nil).StatusCode == http.StatusServiceUnavailable
	}, httpsfront.CheckTTL+10*time.Second, 250*time.Millisecond, "the live session once its check is due")
}

// TerminateSession ends the session and revokes its app session: the
// instance that ran it sends the cookie to the login, and a second
// instance of the pool ends its own session of the cookie on its next
// check and sends the browser to the login.
func TestAppsTerminate(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "grafana", &sitev1.Config{Upstream: up.URL})
	a.runFront(t, a.newJoinToken(t))
	host := "grafana." + e2eAppsDomain
	b0 := a.browser(t, 0, nil)
	b1 := a.browser(t, 1, b0.Jar)
	require.Equal(t, http.StatusOK, a.login(t, b0, host).StatusCode)
	sid, cookie := a.lastSession(t, httpsfront.Name, id), appCookie(t, b0, host)
	require.Eventually(t, func() bool { // the second instance's snapshot
		return do(t, b1, http.MethodGet, "https://"+host+"/", nil).StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)

	require.NoError(t, a.terminate(t, sid, "done"))
	assert.Eventually(t, func() bool {
		return a.count(t, `SELECT count(*) FROM app_session WHERE revoked_at IS NOT NULL`) == 1
	}, 10*time.Second, 50*time.Millisecond, "the app session is revoked")
	a.requireEnded(t, 0, host, cookie)
	assert.Eventually(t, func() bool {
		res := do(t, b1, http.MethodGet, "https://"+host+"/", nil)
		return res.StatusCode == http.StatusFound && res.Header.Get("Location") == "/.werbot/login?next=%2F"
	}, httpsfront.CheckTTL+10*time.Second, 250*time.Millisecond, "the second instance on its next check")
	assert.Eventually(t, func() bool {
		return a.count(t, `SELECT count(*) FROM session WHERE resource_id = $1 AND kind = 'http' AND ended_at IS NOT NULL`, id) == 2
	}, 10*time.Second, 50*time.Millisecond, "both sessions ended")
}
