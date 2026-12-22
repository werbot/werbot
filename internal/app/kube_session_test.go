package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
	"github.com/werbot/werbot/internal/gateway/httpsfront/fronttest"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A token of OpenAppToken reaches the cluster through the front as the user it
// was issued to, with the groups of the user's teams; the journal has the
// request and whom it acted as.
func TestKubeTokenReachesCluster(t *testing.T) {
	k := startKube(t)
	token := k.kubeToken(t)
	seen := k.lastSeen(t)
	assert.Equal(t, "werbot:alice", seen.User)
	assert.Equal(t, k.alice, seen.UID)
	assert.Equal(t, []string{"devs", "ops"}, seen.Groups)
	sid := k.lastSession(t, httpsfront.Name, k.prod)
	assert.Equal(t, map[string][]string{"werbot.io/session": {sid.String()}}, seen.Extra)
	assert.True(t, seen.Header.Get("Authorization") == "Bearer "+k.secret, "signed in as the gateway")

	require.NoError(t, k.terminate(t, sid, "done"))
	line := lineOf(t, k.querylog(t, k.web, sid, token, k.secret), "GET "+kubePods)
	assert.Equal(t, "allow", line.Decision)
	require.Eventually(t, func() bool { return k.pods(t, token).StatusCode == http.StatusUnauthorized }, settle, 50*time.Millisecond,
		"the token of a terminated session is dead")
}

// Only a live token of this cluster opens it: another one gets the answer of
// the front as text, and the cluster sees nothing. The cookie of a browser does
// not count, though its value would open the cluster as a bearer token.
func TestKubeTokenRefusals(t *testing.T) {
	k := startKube(t)
	token := k.kubeToken(t)
	hub, err := openToken(k.cli, k.hub)
	require.NoError(t, err)
	own := k.organization(t)
	live := k.insertToken(t, own, k.gatewayID, k.prod, "now() + interval '1 hour'", "NULL")
	require.Equal(t, http.StatusOK, k.pods(t, live).StatusCode, "positive control: a row as OpenAppToken writes it")
	expired := k.insertToken(t, own, k.gatewayID, k.prod, "now() - interval '1 second'", "NULL")
	revoked := k.insertToken(t, own, k.gatewayID, k.prod, "now() + interval '1 hour'", "now()")
	org := dbtest.Org(t, k.pool)
	foreign := k.insertToken(t, org, dbtest.Gateway(t, k.pool, org, "gw"), dbtest.Resource(t, k.pool, org, "prod", nil), "now() + interval '1 hour'", "NULL")

	before := len(k.sessionRequests())
	for name, tc := range map[string]struct {
		h    http.Header
		code int
		body string
	}{
		"no token":                        {http.Header{}, http.StatusUnauthorized, "werbot: authentication required\n"},
		"the cookie of a browser":         {http.Header{"Cookie": {httpsfront.CookieName + "=" + token}}, http.StatusUnauthorized, "werbot: authentication required\n"},
		"an unknown token":                {http.Header{"Authorization": {"Bearer " + uuid.NewString()}}, http.StatusUnauthorized, "werbot: authentication required\n"},
		"an expired token":                {http.Header{"Authorization": {"Bearer " + expired}}, http.StatusUnauthorized, "werbot: authentication required\n"},
		"a revoked token":                 {http.Header{"Authorization": {"Bearer " + revoked}}, http.StatusUnauthorized, "werbot: authentication required\n"},
		"a token of another organization": {http.Header{"Authorization": {"Bearer " + foreign}}, http.StatusUnauthorized, "werbot: authentication required\n"},
		"a token of another resource":     {http.Header{"Authorization": {"Bearer " + hub.GetToken()}}, http.StatusForbidden, "werbot: access denied\n"},
	} {
		res := k.get(t, tc.h)
		assert.Equal(t, tc.code, res.StatusCode, name)
		assert.Equal(t, tc.body, res.Body, name)
		assert.Empty(t, res.Header.Values("Set-Cookie"), name)
	}
	assert.Len(t, k.sessionRequests(), before)
	assert.Equal(t, http.StatusOK, k.pods(t, token).StatusCode, "the live token goes on")
	for _, page := range []string{"login", "callback"} {
		assert.Equal(t, http.StatusNotFound, do(t, k.browser(t, 0, nil), http.MethodGet, kubeHost+"/.werbot/"+page, nil).StatusCode, page)
	}
}

// A lock on the CLI session ends the cluster session of its token with the
// watch that is open in it.
func TestKubeLockEndsWatch(t *testing.T) {
	k := startKube(t)
	token := k.kubeToken(t)
	sid := k.lastSession(t, httpsfront.Name, k.prod)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, kubeHost+kubePods+"?watch=1", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	c := h2(t, k.browser(t, 0, nil)) // as kubectl
	c.Timeout = time.Minute
	res, err := c.Do(req)
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // ended by the lock
	require.Equal(t, 2, res.ProtoMajor)
	body := bufio.NewReader(res.Body)
	k.kube.Send(t, []byte("{}\n"))
	_, err = body.ReadString('\n')
	require.NoError(t, err, "positive control: the watch works")

	var cli uuid.UUID
	require.NoError(t, k.pool.QueryRow(context.Background(), "SELECT DISTINCT cli_session_id FROM app_session WHERE cli_session_id IS NOT NULL").Scan(&cli))
	lock(t, signIn(t, k.url, "alice@example.com"), "cli_session", cli)
	_, err = body.ReadString('\n')
	require.Error(t, err, "the watch ends")
	k.requireEndedAs(t, sid, "access_revoked")
	assert.Equal(t, http.StatusForbidden, k.pods(t, token).StatusCode)
	require.Eventually(t, func() bool { return k.kube.Open() == 0 }, settle, 50*time.Millisecond, "no connection to the cluster is left")
}

// A client that takes nothing from its watch does not keep it past the session:
// the journal has the end of the watch.
func TestKubeUnreadWatchJournaled(t *testing.T) {
	k := startKube(t)
	for _, proto := range []int{1, 2} {
		token := k.kubeToken(t)
		c := k.browser(t, 0, nil)
		if proto == 2 {
			c = h2(t, c)
		}
		c.Timeout = time.Minute
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, kubeHost+kubeFlood+"?watch=1", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := c.Do(req)
		require.NoError(t, err)
		require.Equal(t, proto, res.ProtoMajor)
		sid := k.lastSession(t, httpsfront.Name, k.prod)
		require.NoError(t, k.terminate(t, sid, "done"))
		var got []string
		for _, l := range k.querylog(t, k.web, sid, token, k.secret) {
			if l.Command == "GET "+kubeFlood {
				got = append(got, l.Kind)
			}
		}
		assert.Equal(t, []string{"stream_start", "request"}, got, "HTTP/%d", proto)
		_ = res.Body.Close()
	}
}

// Nor does a client that stops to read its connection, as a suspended process
// does: the journal has its request, which nothing else shows.
func TestKubeStalledConnectionJournaled(t *testing.T) {
	k := startKube(t)
	token := k.kubeToken(t)
	sid := k.lastSession(t, httpsfront.Name, k.prod)
	c := fronttest.Dial(t, k.fronts[0], &tls.Config{RootCAs: k.roots, ServerName: "prod." + e2eAppsDomain, MinVersion: tls.VersionTLS12})
	c.Get(t, kubeHost+kubeFlood, "Authorization", "Bearer "+token)
	require.Eventually(t, func() bool { return k.events.Load() > 0 }, settle, 10*time.Millisecond)
	k.floodStill(t)
	require.NoError(t, k.terminate(t, sid, "done"))
	assert.Equal(t, "request", lineOf(t, k.querylog(t, k.web, sid, token, k.secret), "GET "+kubeFlood).Kind)
}

// Nor does a client that does not finish the body of its request, over HTTP/1.1.
func TestKubeUnfinishedBodyJournaled(t *testing.T) {
	k := startKube(t)
	token := k.kubeToken(t)
	sid := k.lastSession(t, httpsfront.Name, k.prod)
	c, err := tls.Dial("tcp", k.fronts[0], &tls.Config{RootCAs: k.roots, ServerName: "prod." + e2eAppsDomain, MinVersion: tls.VersionTLS12}) //nolint:noctx // loopback
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Minute)))
	_, err = io.WriteString(c, "POST "+kubePods+" HTTP/1.1\r\nHost: prod."+e2eAppsDomain+"\r\nAuthorization: Bearer "+token+
		"\r\nContent-Type: application/json\r\nContent-Length: 100\r\nExpect: 100-continue\r\n\r\n")
	require.NoError(t, err)
	line, err := bufio.NewReader(c).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 100 Continue\r\n", line, "the gateway reads the body once its own request is on the way")
	_, err = io.WriteString(c, "{")
	require.NoError(t, err)

	ended := time.Now()
	require.NoError(t, k.terminate(t, sid, "done"))
	assert.Equal(t, "request", lineOf(t, k.querylog(t, k.web, sid, token, k.secret), "POST "+kubePods).Kind)
	assert.Less(t, time.Since(ended), 4*time.Second, "before the gateway gives up waiting for the request")
	require.Eventually(t, func() bool { return k.lastSeen(t).Method == http.MethodPost }, settle, 10*time.Millisecond, "the cluster had it")
}

func (k *kubeStack) requireEndedAs(t *testing.T, sid uuid.UUID, reason string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var got string
		require.NoError(c, k.pool.QueryRow(context.Background(), "SELECT coalesce(end_reason, '') FROM session WHERE id = $1", sid).Scan(&got))
		assert.Equal(c, reason, got)
	}, settle, 50*time.Millisecond)
}

// The session of a user who leaves a team that is a group of the cluster ends;
// the next one of the same token has the groups that are left.
func TestKubeTeamChangeEndsSession(t *testing.T) {
	k := startKube(t)
	token := k.kubeToken(t)
	require.Equal(t, []string{"devs", "ops"}, k.lastSeen(t).Groups)
	sid := k.lastSession(t, httpsfront.Name, k.prod)
	other, err := k.teams.CreateTeam(context.Background(), connect.NewRequest(&werbotv1.CreateTeamRequest{Name: "other"}))
	require.NoError(t, err)
	_, err = k.teams.AddTeamMember(context.Background(), connect.NewRequest(&werbotv1.AddTeamMemberRequest{TeamId: other.Msg.GetTeam().GetId(), UserId: k.alice}))
	require.NoError(t, err)
	_, err = k.teams.RemoveTeamMember(context.Background(), connect.NewRequest(&werbotv1.RemoveTeamMemberRequest{TeamId: k.ops, UserId: k.alice}))
	require.NoError(t, err)
	k.requireEndedAs(t, sid, "access_revoked")
	require.Eventually(t, func() bool { return k.pods(t, token).StatusCode == http.StatusOK }, settle, 50*time.Millisecond)
	assert.Equal(t, []string{"devs"}, k.lastSeen(t).Groups)
}
