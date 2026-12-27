package mcpremote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/apperr"
)

const prm = `resource_metadata="https://werbot.test/.well-known/oauth-protected-resource/mcp"`

// GET, DELETE and PUT are 405 with Allow: POST before the token is read.
func TestMethodNotAllowed(t *testing.T) {
	s := newStand(t, nil)
	for _, m := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		res := s.do(t, call{method: m})
		assert.Equal(t, http.StatusMethodNotAllowed, res.StatusCode, m)
		assert.Equal(t, "POST", res.Header.Get("Allow"), m)
	}
	assert.Zero(t, s.verify.count())
}

// An Origin that is not the web UI's or the server's is 403 before the
// token is read; no Origin, the web UI's and the server's go on (here to the
// 401 of a missing token).
func TestOriginCheck(t *testing.T) {
	s := newStand(t, nil)
	for _, o := range []string{"https://evil.example", "http://ui.werbot.test", "https://ui.werbot.test.evil.example"} {
		res := s.do(t, call{header: map[string]string{"Origin": o, "Authorization": ""}})
		assert.Equal(t, http.StatusForbidden, res.StatusCode, o)
	}
	for _, o := range []string{"", webURL, publicURL, "https://UI.werbot.test:443"} {
		res := s.do(t, call{header: map[string]string{"Origin": o, "Authorization": ""}})
		assert.Equal(t, http.StatusUnauthorized, res.StatusCode, o)
	}
	assert.Zero(t, s.verify.count())
}

// An Origin that is no http(s) origin at all (null, garbage, empty value)
// normalises to nothing and is 403.
func TestOriginNullRefused(t *testing.T) {
	s := newStand(t, nil)
	for _, o := range []string{"null", "garbage", "file://", "https://"} {
		res := s.do(t, call{header: map[string]string{"Origin": o}})
		assert.Equal(t, http.StatusForbidden, res.StatusCode, o)
	}
	req, err := http.NewRequest(http.MethodPost, s.srv.URL, strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header["Origin"] = []string{""}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusForbidden, res.StatusCode, "a present empty Origin")
	assert.Zero(t, s.verify.count())

	g := newGuard(Config{PublicURL: publicURL}, s.verify, nil) // no web UI: its origin is ""
	assert.False(t, g.originAllowed([]string{"null"}), "an origin that normalises to nothing never matches")
	assert.False(t, g.originAllowed([]string{publicURL, publicURL}), "two Origin values")
}

// No token is 401 naming the resource metadata; a refused token adds
// error="invalid_token".
func TestUnauthorizedHasResourceMetadata(t *testing.T) {
	s := newStand(t, nil)
	res := s.do(t, call{header: map[string]string{"Authorization": ""}})
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode)
	assert.Equal(t, "Bearer "+prm, res.Header.Get("WWW-Authenticate"))

	for _, a := range []string{"Bearer garbage", "Basic Zm9vOmJhcg==", "Bearer ", "Bearer a b"} {
		res = s.do(t, call{header: map[string]string{"Authorization": a}})
		assert.Equal(t, http.StatusUnauthorized, res.StatusCode, a)
		if a == "Bearer garbage" {
			assert.Equal(t, `Bearer error="invalid_token", `+prm, res.Header.Get("WWW-Authenticate"))
		}
	}
}

// A token for another audience or client kind, without an agent or client
// session, or expired, is 401 invalid_token; no run starts, no gateway is
// dialled.
func TestForeignAudienceRejected(t *testing.T) {
	s := newStand(t, nil)
	cases := map[string]func(*Token){
		"api audience":  func(t *Token) { t.Audience = "werbot-api" },
		"cli client":    func(t *Token) { t.ClientKind = "cli" },
		"no agent":      func(t *Token) { t.AgentID = uuid.Nil },
		"no session":    func(t *Token) { t.CLISessionID = uuid.Nil },
		"expired":       func(t *Token) { t.Expiry = t.Expiry.AddDate(0, 0, -1) },
		"no expiry":     func(t *Token) { t.Expiry = time.Time{} },
		"trailing path": func(t *Token) { t.Audience = Resource(publicURL) + "/" },
	}
	for name, edit := range cases {
		tok := s.token
		edit(&tok)
		raw := strings.ReplaceAll(name, " ", "-")
		s.verify.tokens[raw] = tok
		c := newCall(1, "run_status", map[string]any{})
		c.header["Authorization"] = "Bearer " + raw
		res := s.do(t, c)
		assert.Equal(t, http.StatusUnauthorized, res.StatusCode, name)
		assert.Contains(t, res.Header.Get("WWW-Authenticate"), `error="invalid_token"`, name)
	}
	assert.Empty(t, s.runs.seen())
	assert.Empty(t, s.dialer.seen())
}

// A token without scope mcp is 403 insufficient_scope.
func TestInsufficientScope(t *testing.T) {
	s := newStand(t, nil)
	tok := s.token
	tok.Scopes = []string{"offline_access"}
	s.verify.tokens["noscope"] = tok
	c := newCall(1, "ssh_exec", map[string]any{"resource": "web1", "command": "id"})
	c.header["Authorization"] = "Bearer noscope"
	res := s.do(t, c)
	assert.Equal(t, http.StatusForbidden, res.StatusCode)
	assert.Equal(t, `Bearer error="insufficient_scope", scope="mcp", `+prm, res.Header.Get("WWW-Authenticate"))
	assert.Empty(t, s.runs.seen())
	assert.Empty(t, s.dialer.seen())
}

// A Handler without its limiter, verifier, runs or dialer refuses to start.
func TestHandlerIncompleteConfig(t *testing.T) {
	s := newStand(t, nil)
	cfg := Config{PublicURL: publicURL, Allow: func(context.Context, string, int, time.Duration) (bool, error) { return true, nil }}
	api := mcpserver.AgentAPI{Resources: s.api, Requests: s.api, Agents: s.api}
	assert.Panics(t, func() { Handler(Config{PublicURL: publicURL}, s.verify, s.runs, s.dialer, api, nil) })
	assert.Panics(t, func() { Handler(cfg, nil, s.runs, s.dialer, api, nil) })
	assert.Panics(t, func() { Handler(cfg, s.verify, nil, s.dialer, api, nil) })
	assert.Panics(t, func() { Handler(cfg, s.verify, s.runs, nil, api, nil) })
}

// Every request counts against mcp:<cli_session_id> at 600 a minute: over
// it is 429 Retry-After 60, a failing limiter 503.
func TestRateLimit(t *testing.T) {
	s := newStand(t, nil)
	c := newCall(1, "run_status", map[string]any{})
	assert.Equal(t, http.StatusOK, s.do(t, c).StatusCode)
	assert.Equal(t, []string{"mcp:" + s.token.CLISessionID.String() + " 600 1m0s"}, s.allowed)

	s.allow = func() (bool, error) { return false, nil }
	res := s.do(t, c)
	assert.Equal(t, http.StatusTooManyRequests, res.StatusCode)
	assert.Equal(t, "60", res.Header.Get("Retry-After"))

	s.allow = func() (bool, error) { return true, errors.New("db down") }
	assert.Equal(t, http.StatusServiceUnavailable, s.do(t, c).StatusCode)
	assert.Len(t, s.runs.seen(), 1, "only the allowed call ran")
}

// The ctx of the HTTP request reaches the tool in stateless mode: the token
// the guard verified is what the run starts with.
func TestSDKStatelessContext(t *testing.T) {
	s := newStand(t, nil)
	res, err := s.client(t, "").CallTool(context.Background(), &mcp.CallToolParams{Name: "run_status", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	ps := s.api.principals()
	require.Len(t, ps, 1)
	assert.Equal(t, s.token.UserID, ps[0].UserID)
}

// server/discover starts no run; tools/list (for the proxy tools, Owner O1)
// and tools/call find or start it, with the client of _meta clientInfo, and
// list and tool run as the agent of the token in that run.
func TestToolsCallStartsRun(t *testing.T) {
	s := newStand(t, nil)
	cs := s.client(t, "")
	assert.Empty(t, s.runs.seen())
	_, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"claude-code"}, s.runs.seen())
	s.api.mu.Lock()
	lists := slices.Clone(s.api.proxies)
	s.api.mu.Unlock()
	require.Len(t, lists, 1)
	require.NotNil(t, lists[0].RunID)
	assert.Equal(t, s.runs.run.RunID, *lists[0].RunID)

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "run_status", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	assert.Equal(t, []string{"claude-code", "claude-code"}, s.runs.seen())
	p := s.api.principals()[0]
	require.NotNil(t, p.RunID)
	require.NotNil(t, p.AgentID)
	assert.Equal(t, s.runs.run.RunID, *p.RunID)
	assert.Equal(t, s.token.AgentID, *p.AgentID)
	assert.Equal(t, "member", p.Role)
	assert.Equal(t, s.token.CLISessionID, p.CLISessionID)
	assert.Equal(t, s.token.OrgID, p.OrgID)
	assert.Equal(t, "oauth", p.AuthMethod)
}

// A refused run is the tool error with its text (an unknown cause is
// masked); the gateway is never dialled.
func TestPausedRunIsToolError(t *testing.T) {
	s := newStand(t, func() *testPipe { return execPipe("closed", exitCode(0)) })
	cs := s.client(t, "")
	for err, want := range map[error]string{
		fmt.Errorf("agent run is paused: %w", apperr.ErrFailedPrecondition): "agent run is paused: failed precondition",
		errors.New("pgx: connection refused"):                               "internal error",
		fmt.Errorf("start: %w", &pgconn.PgError{Code: "55P03"}):             "busy, try again later",
	} {
		s.runs.err = err
		res, cerr := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "ssh_exec", Arguments: map[string]any{"resource": "web1", "command": "id"}})
		require.NoError(t, cerr)
		require.True(t, res.IsError)
		assert.Equal(t, want, res.Content[0].(*mcp.TextContent).Text)
	}
	assert.Empty(t, s.dialer.seen())
}

// A go-sdk client of 2025-11-25 initializes, lists and calls the tools; no
// response carries a session id.
func TestLegacyClient(t *testing.T) {
	s := newStand(t, nil)
	cs := s.client(t, "2025-11-25")
	_, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "run_status", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	raw := s.do(t, legacyCall(7))
	assert.Equal(t, http.StatusOK, raw.StatusCode)
	assert.Empty(t, raw.Header.Get("Mcp-Session-Id"))
}

// The endpoint answers a request on loopback whose Host is the public name
// (a reverse proxy or werbot web on the same host): the Origin guard
// replaces the go-sdk's localhost protection.
func TestBehindLocalProxy(t *testing.T) {
	s := newStand(t, nil)
	c := newCall(1, "run_status", map[string]any{})
	req, err := http.NewRequest(http.MethodPost, s.srv.URL, strings.NewReader(c.body))
	require.NoError(t, err)
	req.Host = "werbot.test"
	for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
		"Authorization": "Bearer " + rawGood, "Origin": publicURL} {
		req.Header.Set(k, v)
	}
	for k, v := range c.header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)
}

// The protected resource metadata names the endpoint exactly as the token
// audience, the server as its authorization server and scope mcp.
func TestResourceMetadata(t *testing.T) {
	rec := httptest.NewRecorder()
	ResourceMetadataHandler(Config{PublicURL: publicURL}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var doc map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
	assert.Equal(t, map[string]any{"resource": "https://werbot.test/mcp", "authorization_servers": []any{publicURL},
		"scopes_supported": []any{"mcp"}, "bearer_methods_supported": []any{"header"}, "resource_name": "Werbot"}, doc)
}

// A tools/call counts one observation of the overhead histogram.
func TestOverheadMetric(t *testing.T) {
	s := newStand(t, nil)
	_, err := s.client(t, "").CallTool(context.Background(), &mcp.CallToolParams{Name: "run_status", Arguments: map[string]any{}})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	s.metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Contains(t, rec.Body.String(), "werbot_mcp_tool_overhead_seconds_count 1\n")
}
