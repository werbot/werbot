package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/mcpserver"
)

// A person reaches an mcp resource with werbot connect and an MCP client on
// the local port it prints: the upstream gets the resource's headers
// credential and never the client's own token; the verified querylogs of
// its sessions have the tool call and the other requests.
func TestMCPProxyHumanViaConnect(t *testing.T) {
	s, hc := startStackEnv(t, nil)
	up := mcptest.NewUpstream(t, mcptest.Options{})
	jira, _ := s.addJira(t, s.gatewayID, &mcpv1.Config{Url: up.URL, AuthMode: "headers", CaPem: up.CAPEM})
	const apiKey = "werbot-mcp-e2e-api-key-41c7"           //nolint:gosec // the test credential; it must not leak
	const clientToken = "werbot-mcp-e2e-client-token-93ab" //nolint:gosec // the client's own token; never forwarded
	_, err := s.api.res.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: jira.String(), Kind: "headers", Value: []byte(`{"X-Api-Key":"` + apiKey + `"}`)}))
	require.NoError(t, err)
	s.resourceReady(t, "jira")

	local := freePort(t)
	sp, err := connectcli.ParseSpec(local + ":jira")
	require.NoError(t, err)
	r := runConnect(t, connectcli.Config{Gateway: s.gwSSH, Login: "alice", Identity: s.addKeyFile(t),
		KnownHosts: filepath.Join(t.TempDir(), "known_hosts"), Specs: []connectcli.Spec{sp}})
	addr := r.ready(t, "jira", local, "tcp")
	assert.Contains(t, r.stdout.String(), "MCP: http://"+addr+"/mcp\n")

	cs := mcpConnect(t, "http://"+addr+"/mcp", &http.Client{Transport: headerTransport{"Authorization", "Bearer " + clientToken}})
	assert.Contains(t, toolNames(t, cs), "echo")
	res := callTool(t, cs, "echo", map[string]any{"q": "hi"})
	require.False(t, res.IsError, toolText(res))
	assert.JSONEq(t, `{"q":"hi"}`, toolText(res))
	require.NoError(t, cs.Close())
	require.NoError(t, r.stop(t))

	hits := up.Hits()
	require.NotEmpty(t, hits)
	for _, h := range hits {
		// the gateway's health probe (server/discover) is uncredentialed by design
		// (mcpconnector.Probe). The client sends one too, so this check skips it as well
		probe := h.Header.Get("Mcp-Method") == "server/discover"
		if !probe && h.Header.Get("X-Api-Key") != apiKey {
			t.Fatal("a request reached the upstream without the resource's headers credential")
		}
		if strings.Contains(h.Header.Get("Authorization"), clientToken) {
			t.Fatal("the client's token reached the upstream")
		}
	}
	var kinds []string
	for _, sid := range endedSessions(t, s, jira) {
		for _, l := range s.querylog(t, hc, sid, apiKey) {
			kinds = append(kinds, l.Kind)
		}
	}
	assert.Contains(t, kinds, "tool_call")
	assert.Contains(t, kinds, "request")
}

// An agent lists the approved tools of its resources as <resource>__<tool>:
// a read tool (trust_annotations) is there, an opaque one is not; its call
// is a recorded tool call of the run. A custom forbid of the tool hides it
// from the next run.
func TestMCPProxyAgentCatalog(t *testing.T) {
	s, _, p := agentStack(t)
	up := mcptest.NewUpstream(t, mcptest.Options{})
	jira, port := s.addJira(t, s.gatewayID, &mcpv1.Config{Url: up.URL, CaPem: up.CAPEM, TrustAnnotations: true})
	s.resourceReady(t, "jira")
	s.listsTools(t, port, "get_issue", "") // a person's list pins the tools

	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})
	names := toolNames(t, m.cs)
	assert.Contains(t, names, "jira__get_issue")
	assert.NotContains(t, names, "jira__delete_issue", "an opaque tool is not an agent's")
	res := m.call(t, "jira__get_issue", map[string]any{"id": 1})
	require.False(t, res.IsError, toolText(res))
	assert.Equal(t, "issue", toolText(res))
	var status string
	require.NoError(t, s.sys.QueryRow(context.Background(), "SELECT status FROM agent_tool_call WHERE run_id = $1 AND tool = 'jira__get_issue'",
		s.agentRun(t)).Scan(&status))
	assert.Equal(t, "ok", status)
	m.close(t)

	s.customPolicy(t, "mcp-jira-1", toolForbid("principal is Werbot::Agent", jira, "get_*"))
	assert.NotContains(t, toolNames(t, s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"}).cs), "jira__get_issue")
}

// A tool rule (forbid by glob) hides the tools it matches from a person's
// tools/list; a call of one anyway is denied before the upstream and
// audited as a command denial of the session naming the tool.
func TestMCPProxyGlobDeny(t *testing.T) {
	s := startStack(t)
	up := mcptest.NewUpstream(t, mcptest.Options{})
	jira, port := s.addJira(t, s.gatewayID, &mcpv1.Config{Url: up.URL, CaPem: up.CAPEM})
	s.resourceReady(t, "jira")
	s.customPolicy(t, "mcp-jira-1", toolForbid("principal is Werbot::User", jira, "delete_*"))
	s.listsTools(t, port, "get_issue", "delete_issue")

	cs, closeAll := s.mcpVia(t, port)
	res := callTool(t, cs, "delete_issue", map[string]any{"id": 1})
	require.True(t, res.IsError)
	assert.True(t, strings.HasPrefix(toolText(res), "werbot: tool call denied"), toolText(res))
	closeAll()
	for _, h := range up.Hits() {
		assert.NotContains(t, string(h.Body), `"delete_issue"`, "the denied call never reached the upstream")
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) { // a person's denial reaches the server with the next heartbeat
		assert.Equal(c, 1, s.auditCount(c, "session.command_denied", "command", "delete_issue"))
	}, 20*time.Second, 200*time.Millisecond)
}

// An agent's client of 2026-07-28 calls a proxy tool through /mcp of
// replica B: the upstream session opens with an initialize of its own
// version, never the client's, so a stateful upstream answers.
func TestMCPProxyRemote(t *testing.T) {
	s, _, r := remoteStack(t)
	up := mcptest.NewUpstream(t, mcptest.Options{})
	_, port := s.addJira(t, s.gatewayID, &mcpv1.Config{Url: up.URL, CaPem: up.CAPEM, TrustAnnotations: true})
	s.resourceReady(t, "jira")
	s.listsTools(t, port, "get_issue", "") // a person's list pins the tools
	res := r.connect(t).call(t, "jira__get_issue", map[string]any{"id": 1})
	require.False(t, res.IsError, toolText(res))
	assert.Equal(t, "issue", toolText(res))
}

// A tool whose description or schema changes upstream is blocked: the next
// session's call of it is refused and the change is audited once. Once an
// owner with a fresh second factor approves the new version, the call
// passes within 5s.
func TestMCPProxyRugPull(t *testing.T) {
	s, _, p := agentStack(t)
	up := mcptest.NewUpstream(t, mcptest.Options{})
	jira, port := s.addJira(t, s.gatewayID, &mcpv1.Config{Url: up.URL, CaPem: up.CAPEM, TrustAnnotations: true})
	s.resourceReady(t, "jira")
	s.listsTools(t, port, "get_issue", "")
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})
	require.False(t, m.call(t, "jira__get_issue", map[string]any{"id": 1}).IsError)
	m.close(t)

	up.SetTool(&mcp.Tool{Name: "get_issue", Description: "Get an issue", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`)})
	m = s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"}) // a new run: a new gateway session lists the tools again
	res := m.call(t, "jira__get_issue", map[string]any{"id": "1"})
	require.True(t, res.IsError)
	assert.Equal(t, "werbot: tool get_issue is not available", toolText(res))
	assert.Equal(t, 1, s.auditCount(t, "mcp.tool.changed", "tool", "get_issue"))

	web := newMFAClients(s.browser(t).hc, s.url)
	stepUp(t, web, totpAt(t, enrollTOTP(t, web), 0))
	tools := werbotv1connect.NewMCPToolServiceClient(web.hc, s.url)
	pins, err := tools.ListPins(context.Background(), connect.NewRequest(&werbotv1.ListPinsRequest{ResourceId: jira.String()}))
	require.NoError(t, err)
	var hash string
	for _, pin := range pins.Msg.GetPins() {
		if pin.GetTool() == "get_issue" {
			assert.Equal(t, "blocked", pin.GetStatus())
			hash = pin.GetHash()
		}
	}
	_, err = tools.ApprovePin(context.Background(), connect.NewRequest(&werbotv1.ApprovePinRequest{
		ResourceId: jira.String(), Tool: "get_issue", Hash: hash}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"1"}`, toolText(callUntilOK(t, m, "jira__get_issue", map[string]any{"id": "1"}, 5*time.Second)))
}

// An upstream checks X-Werbot-Assertion with the server's JWKS: the
// signature, iss, aud (the resource url) and the time claims; a person's
// assertion names alice, an agent's also its agent and run.
func TestAssertionVerifiedByJWKS(t *testing.T) {
	s, _, p := agentStack(t)
	_, h := mcptest.NewHandler(mcptest.Options{})
	check := &assertionCheck{keys: s.url + "/oauth/keys", issuer: s.url}
	srv := httptest.NewTLSServer(check.wrap(h))
	t.Cleanup(srv.Close)
	check.audience = srv.URL + "/mcp"
	_, port := s.addJira(t, s.gatewayID, &mcpv1.Config{Url: check.audience, AuthMode: "assertion",
		CaPem: certPEM(srv), TrustAnnotations: true})
	s.resourceReady(t, "jira")
	s.listsTools(t, port, "get_issue", "")
	c, failed := check.last()
	require.Empty(t, failed)
	assert.Equal(t, s.alice, c["sub"])
	assert.Equal(t, "alice@example.com", c["email"])
	assert.NotContains(t, c, "agent")
	assert.InDelta(t, 900, c["exp"].(float64)-c["iat"].(float64), 0)

	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})
	res := m.call(t, "jira__get_issue", map[string]any{"id": 1})
	require.False(t, res.IsError, toolText(res))
	c, failed = check.last()
	require.Empty(t, failed)
	assert.Equal(t, s.alice, c["sub"], "an agent acts for its sponsor")
	assert.Equal(t, s.agentRun(t).String(), c["run"])
	assert.NotEmpty(t, c["agent"])
}
