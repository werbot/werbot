package app

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connectcli"
)

// A WebSocket of a site works over the local port of werbot connect as over the
// front: its session is open while it lives and ends with it.
func TestAppsConnectWebSocket(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "chat", &sitev1.Config{Upstream: up.URL, AllowWebsocket: true})
	a.resourceReady(t, "chat")
	port := freePort(t)
	sp, err := connectcli.ParseSpec(port + ":chat")
	require.NoError(t, err)
	r := runConnect(t, connectcli.Config{Gateway: a.gwSSH, Login: "alice", Identity: a.addKeyFile(t),
		KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), Specs: []connectcli.Spec{sp}})
	require.Eventually(t, func() bool { return localToken.MatchString(r.stdout.String()) },
		10*time.Second, 10*time.Millisecond, "stderr %q", r.stderr.String())
	token := localToken.FindStringSubmatch(r.stdout.String())[1]

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://127.0.0.1:"+port+"/ws", &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the body
		HTTPHeader: http.Header{connectcli.SessionHeader: {token}}})
	require.NoError(t, err)
	defer c.CloseNow() //nolint:errcheck // test client
	for range 2 {
		require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("ping")))
		_, got, err := c.Read(ctx)
		require.NoError(t, err)
		assert.Equal(t, "ping", string(got))
	}
	open := func() int {
		return a.count(t, `SELECT count(*) FROM session WHERE resource_id = $1 AND kind = 'stream' AND ended_at IS NULL`, id)
	}
	assert.Equal(t, 1, open(), "the session lives as long as the WebSocket")
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
	require.Eventually(t, func() bool { return open() == 0 }, 10*time.Second, 20*time.Millisecond, "and ends with it")
	sid := a.lastSession(t, "ssh", id)
	require.NoError(t, r.stop(t))
	requests := 0
	for _, l := range a.querylog(t, a.web, sid, token) {
		if l.Kind == "request" {
			requests++
		}
	}
	assert.Equal(t, 1, requests, "the WebSocket is one request of the log")
}
