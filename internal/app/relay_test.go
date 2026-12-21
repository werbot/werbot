package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

// relayOpen opens the relay of pool at api with the Authorization header authz
// and returns the first message of the gateway, or the status and body that
// refused it.
func relayOpen(t *testing.T, hc *http.Client, api, pool, authz string) (banner string, status int, body string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wsWait)
	defer cancel()
	hdr := http.Header{}
	if authz != "" {
		hdr.Set("Authorization", authz)
	}
	conn, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(api, "http")+"/v1/ssh/"+pool, //nolint:bodyclose // websocket.Dial owns the body
		&websocket.DialOptions{HTTPClient: hc, HTTPHeader: hdr})
	if err != nil {
		require.NotNil(t, res, err)
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return "", res.StatusCode, string(b)
	}
	defer func() { _ = conn.CloseNow() }()
	_, b, err := conn.Read(ctx)
	require.NoError(t, err)
	return string(b), res.StatusCode, ""
}

// The route of the server, over the replica that does not hold the gateway's
// tunnel: the tokens of the CLI and of an agent run reach the gateway's SSH
// server; a browser session and an MCP token are not accepted, and a pool with
// the relay off answers like an unknown one.
func TestRelayRoute(t *testing.T) {
	s := startStack(t)
	b := s.startRemoteReplica(t)
	_, cli := (&stack{url: b.url}).cliLogin(t, false)
	token, err := cli.Token(t.Context())
	require.NoError(t, err)
	run, err := cli.ExchangeAgent(t.Context(), "ops", "claude-code", "")
	require.NoError(t, err)
	mcpToken, _ := b.connect(t).accessToken(t)
	browser := browserOn(t, b.url)
	pool := s.gatewayID.String()
	tickets := func() int { return s.count(t, "SELECT count(*) FROM stream_ticket WHERE mode = 'relay'") }

	for name, hc := range map[string]*http.Client{"CLI": cli.HTTPClient(), "agent run": run.HTTPClient()} {
		banner, status, body := relayOpen(t, hc, b.url, pool, "")
		require.Equal(t, http.StatusSwitchingProtocols, status, "%s: %s", name, body)
		assert.True(t, strings.HasPrefix(banner, "SSH-2.0-"), "%s: %q", name, banner)
	}
	require.Equal(t, 2, tickets())

	for name, c := range map[string]struct {
		hc    *http.Client
		authz string
	}{
		"nothing":            {http.DefaultClient, ""},
		"browser session":    {browser.hc, ""},
		"MCP token":          {http.DefaultClient, "Bearer " + mcpToken},
		"session, bad token": {browser.hc, "Bearer x"},
	} {
		_, status, _ := relayOpen(t, c.hc, b.url, pool, c.authz)
		assert.Equal(t, http.StatusUnauthorized, status, name)
	}

	_, status, unknown := relayOpen(t, http.DefaultClient, b.url, uuid.NewString(), "Bearer "+token)
	assert.Equal(t, http.StatusNotFound, status)
	_, err = s.sys.Exec(t.Context(), "UPDATE gateway SET relay = false WHERE id = $1", s.gatewayID)
	require.NoError(t, err)
	_, status, off := relayOpen(t, http.DefaultClient, b.url, pool, "Bearer "+token)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, unknown, off)
	assert.Equal(t, 2, tickets(), "no refusal issued a ticket")

	_, err = browser.sessions.ListCLISessions(t.Context(), connect.NewRequest(&werbotv1.ListCLISessionsRequest{}))
	require.NoError(t, err, "the browser session itself is good")
}

// An agent run token reaches the SSH relay besides the API procedures; every
// other route stays closed to it, and other principals go everywhere.
func TestAgentRoutesRelay(t *testing.T) {
	h := agentRoutes(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	id := uuid.New()
	run := principal.Principal{AuthMethod: principal.AuthMethodOAuth, AgentID: &id, RunID: &id}
	status := func(p principal.Principal, path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(principal.With(t.Context(), p)))
		return rec.Code
	}
	for _, path := range []string{"/v1/ssh/" + id.String(), "/werbot.v1.SystemService/GetVersion"} {
		assert.Equal(t, http.StatusNoContent, status(run, path), path)
	}
	for _, path := range []string{"/", "/v1/", "/v1/ssh", "/v1/sshx/" + id.String(), "/api/recordings/x.cast", "/api/terminal", "/oauth/token"} {
		assert.Equal(t, http.StatusForbidden, status(run, path), path)
		assert.Equal(t, http.StatusNoContent, status(principal.Principal{AuthMethod: principal.AuthMethodOAuth}, path), path)
	}
}
