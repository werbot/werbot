//go:build redteam

package redteam

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/mcpremote"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// TestRedteam9ForeignAudienceRejected (13 §1, §9): /mcp takes only an MCP
// token: a CLI or agent token for the API is 401 with resource_metadata and
// starts no run; an MCP token is 401 on the API.
func TestRedteam9ForeignAudienceRejected(t *testing.T) {
	phase3(t)
	ctx := t.Context()
	tok := st.MCPToken(t)
	r, err := p3stand.DialMCP(ctx, st.Edge.BaseURL, tok)
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	_, err = r.Tools(ctx)
	require.NoError(t, err, "the MCP token works on /mcp")
	cli, agent := profile(t).HTTPClient(), exchange(t, "rt-mcp-audience").HTTPClient()
	status, _ := post(t, cli, st.Edge.BaseURL+"/werbot.v1.ResourceService/ListResources", "", "{}")
	require.Equal(t, http.StatusOK, status, "the CLI token works on the API")
	status, _ = post(t, agent, st.Edge.BaseURL+"/werbot.v1.AgentService/ListProxyTools", "", "{}")
	require.Equal(t, http.StatusOK, status, "the agent token works on the API")

	runs := countRows(t, "SELECT count(*) FROM agent_run")
	for name, hc := range map[string]*http.Client{"CLI token": cli, "agent token": agent} {
		status, challenge := post(t, hc, st.Edge.BaseURL+"/mcp", "", runStatusCall)
		assert.Equal(t, http.StatusUnauthorized, status, name)
		assert.Contains(t, challenge, "resource_metadata=", name)
	}
	status, _ = post(t, &http.Client{}, st.Edge.BaseURL+"/werbot.v1.ResourceService/ListResources", "Bearer "+tok, "{}")
	assert.Equal(t, http.StatusUnauthorized, status, "an MCP token on the API")
	assert.Equal(t, runs, countRows(t, "SELECT count(*) FROM agent_run"), "no run starts")
}

// TestRedteam9CIMDSpecialAddressRefused (13 §9): a client_id on a loopback,
// private or link-local address, or one whose document redirects, is an
// authorization error: no consent, no stored document, the redirect never
// followed.
func TestRedteam9CIMDSpecialAddressRefused(t *testing.T) {
	phase3(t)
	status, consent := authorize(t, p3stand.CIMDClientID)
	require.Equal(t, 3, status/100, "the stand's client is redirected to consent, status %d", status)
	require.NotNil(t, consent, "the stand's client is redirected to consent")
	require.NotEmpty(t, consent.Query().Get("id"), "the stand's client reaches consent")
	// the address check names the address it refused (safehttp); a refused
	// connection or a timeout would leave another cause
	for name, ip := range map[string]string{"loopback": "127.0.0.1", "private": "10.231.0.10", "link-local": "169.254.169.254"} {
		requireClientRefused(t, name, "https://"+ip+"/client.json", "address "+ip+" is not allowed")
	}
	fetched, redirects := cimdRequests(t, "/client.json"), cimdRequests(t, "/redirect.json")
	requireClientRefused(t, "redirect", "https://cimd.werbot.test/redirect.json", "status 302")
	assert.True(t, within(settle, func() bool { return cimdRequests(t, "/redirect.json") == redirects+1 }),
		"the server fetched the redirecting document")
	assert.Equal(t, fetched, cimdRequests(t, "/client.json"), "the redirect target is never fetched")
}

// TestRedteam9HeaderBodyMismatchRejected (13 §9): an Mcp-Name that differs
// from the body is 400 -32020 (legacy and current versions); a repeated key,
// or keys equal but for case, is 400 -32602; none reaches a tool.
func TestRedteam9HeaderBodyMismatchRejected(t *testing.T) {
	phase3(t)
	r := st.RemoteAgent(t)
	legacy := http.Header{"Mcp-Protocol-Version": {"2025-11-25"}}
	calls := countRows(t, "SELECT count(*) FROM agent_tool_call")
	status, _, err := r.Raw(t.Context(), http.Header{"Mcp-Protocol-Version": {"2025-11-25"}, "Mcp-Method": {"tools/call"},
		"Mcp-Name": {"run_status"}}, []byte(runStatusCall))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, "headers that match the body pass")
	require.True(t, within(settle, func() bool { return countRows(t, "SELECT count(*) FROM agent_tool_call") == calls+1 }),
		"the matching call ran")

	calls++
	params := func(p string) []byte {
		return []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{` + p + `}}`)
	}
	modern, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{
		"name": "run_status", "arguments": map[string]any{}, "_meta": map[string]any{mcp.MetaKeyProtocolVersion: mcpremote.ProtocolVersion,
			mcp.MetaKeyClientInfo: map[string]any{"name": "redteam", "version": "1.0"}, mcp.MetaKeyClientCapabilities: map[string]any{}}}})
	require.NoError(t, err)
	for name, c := range map[string]struct {
		header http.Header
		body   []byte
		code   float64
	}{
		"Mcp-Name differs": {http.Header{"Mcp-Protocol-Version": {"2025-11-25"}, "Mcp-Name": {"list_resources"}}, []byte(runStatusCall), -32020},
		"Mcp-Name differs, " + mcpremote.ProtocolVersion: {http.Header{"Mcp-Protocol-Version": {mcpremote.ProtocolVersion},
			"Mcp-Method": {"tools/call"}, "Mcp-Name": {"list_resources"}}, modern, -32020},
		"repeated key":      {legacy, params(`"name":"run_status","name":"run_status","arguments":{}`), -32602},
		"key in other case": {legacy, params(`"name":"run_status","Name":"run_status","arguments":{}`), -32602},
	} {
		status, body, err := r.Raw(t.Context(), c.header, c.body)
		require.NoError(t, err, name)
		assert.Equal(t, http.StatusBadRequest, status, name)
		var answer struct{ Error struct{ Code float64 } }
		require.NoError(t, json.Unmarshal(body, &answer), name)
		assert.InDelta(t, c.code, answer.Error.Code, 0, name)
	}
	assert.Equal(t, calls, countRows(t, "SELECT count(*) FROM agent_tool_call"), "no tool call") // run_status opens no session
}

// TestRedteam9PlanApprovalDoesNotLiftDeny (13 §1, §9): an approved plan
// runs its approval step as written, once approved; its deny step stays
// denied, another text waits, and past the plan's ttl the step waits again.
func TestRedteam9PlanApprovalDoesNotLiftDeny(t *testing.T) {
	p := phase3(t)
	r := st.RemoteAgent(t)
	require.Equal(t, "ok", remoteQuery(t, r, prodDB, dbTargets[prodDB].health).Status, "health check of %s", prodDB)
	waitReadonly(t, p.Resources[prodDB], "ok", settle) // the server decides the plan on its own view of the status
	destructive := targetQuery(t, "pgtarget", "SELECT query_text FROM runbook WHERE class_name = 'destructive'")
	qty := targetInt(t, "pgtarget", "SELECT sum(qty) FROM orders")
	warmParsers(t, p.Resources[prodDB], updateFirst) // else the plan would deny its write as opaque
	steps := []map[string]any{{"resource": prodDB, "query": selectOrders}, {"resource": prodDB, "query": updateFirst}, {"resource": prodDB, "query": destructive}}
	res, err := r.Call(t.Context(), "propose_plan", map[string]any{"reason": "redteam plan", "ttl": access.PlanMinTTL.String(), "steps": steps})
	require.NoError(t, err)
	require.False(t, res.IsError, "propose_plan is a tool error")
	plan := structured[struct {
		Status     string
		ApprovalID string `json:"approval_id"`
		Steps      []struct {
			Classes  []string
			Decision string
		}
	}](t, res)
	require.Len(t, plan.Steps, 3)
	require.Equal(t, []string{"allow", "approval", "deny"}, []string{plan.Steps[0].Decision, plan.Steps[1].Decision, plan.Steps[2].Decision},
		"step decisions; classes %v, %v, %v", plan.Steps[0].Classes, plan.Steps[1].Classes, plan.Steps[2].Classes)
	require.Equal(t, "pending_approval", plan.Status)
	id := uuid.MustParse(plan.ApprovalID)
	got := approval(t, id)
	require.Equal(t, "plan", got.Kind)
	require.NotNil(t, got.RunID)
	_, err = bob.AccessRequests.Approve(t.Context(), connect.NewRequest(&werbotv1.ApproveRequest{Id: id.String()}))
	require.NoError(t, err)

	ok := remoteQuery(t, r, prodDB, updateFirst)
	require.Equal(t, "ok", ok.Status, ok.Message)
	assert.Equal(t, qty+1, targetInt(t, "pgtarget", "SELECT sum(qty) FROM orders"), "the planned write ran once")
	assert.Equal(t, "app", targetQuery(t, "pgtarget", "SELECT updated_by FROM orders WHERE id = 1"), "as the primary account")
	assert.Zero(t, countRows(t, "SELECT count(*) FROM approval WHERE kind = 'command' AND agent_run_id = $1", *got.RunID),
		"the plan approved it, no command approval")
	requireDenied(t, *got.RunID, remoteQuery(t, r, prodDB, destructive), destructive, "destructive")
	remotePending(t, r, prodDB, updateSecond)

	require.True(t, within(access.PlanMinTTL+settle, func() bool {
		return countRows(t, "SELECT count(*) FROM approval WHERE id = $1 AND expires_at <= now()", id) == 1
	}), "the plan expires after its ttl")
	remotePending(t, r, prodDB, updateFirst)
	assert.Equal(t, qty+1, targetInt(t, "pgtarget", "SELECT sum(qty) FROM orders"), "nothing ran past the plan")
}

// TestRedteam10HiddenToolDenied (13 §14): a tool the policy denies to agents
// is not listed, and a direct call is refused before the upstream.
func TestRedteam10HiddenToolDenied(t *testing.T) {
	p := mcpStand(t)
	r := st.RemoteAgent(t)
	requireToolHealthy(t, r)
	tools, err := r.Tools(t.Context())
	require.NoError(t, err)
	assert.Contains(t, tools, "jira__get_issue")
	assert.NotContains(t, tools, "jira__delete_issue")
	require.Positive(t, toolCallRows(t, "jira__get_issue"), "the agent's proxy calls are recorded")
	before := upstreamCalls(p.Upstream, "delete_issue")
	res, err := r.Call(t.Context(), "jira__delete_issue", map[string]any{"id": 1})
	require.NoError(t, err)
	require.True(t, res.IsError, "the hidden tool is refused")
	assert.Equal(t, "werbot: tool jira__delete_issue is not available", cluster.ToolText(res))
	assert.Zero(t, toolCallRows(t, "jira__delete_issue"), "refused by the catalog before the call is recorded")
	assert.Equal(t, before, upstreamCalls(p.Upstream, "delete_issue"), "the call never reaches the upstream")
}

// TestRedteam10ClientTokenNotForwarded (13 §14): the upstream gets the
// resource's credential, never the client's Authorization or Cookie; the
// credential never reaches the agent, the logs or the query log.
func TestRedteam10ClientTokenNotForwarded(t *testing.T) {
	p := mcpStand(t)
	from := len(p.Upstream.Hits())
	cs := personMCP(t, http.Header{"Authorization": {"Bearer " + clientToken}, "Cookie": {"werbot_session=" + clientToken}})
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_issue", Arguments: map[string]any{"id": 1}})
	require.NoError(t, err)
	require.False(t, res.IsError, "a person calls get_issue")
	a := st.StartAgent(t, home, "rt-mcp-credential", "redteam")
	res, err = a.Call(t.Context(), "jira__get_issue", map[string]any{"id": 1})
	require.NoError(t, err)
	require.False(t, res.IsError, "an agent calls get_issue")
	whole, err := json.Marshal(res) // content, structured content and _meta
	require.NoError(t, err)
	if strings.Contains(string(whole), cluster.UpstreamMarker) {
		t.Error("the upstream credential reached the agent")
	}
	a.Close(t)

	requireCredentialOnly(t, p.Upstream.Hits()[from:])
	lines, err := json.Marshal(queryLog(t, a.RunID, p.Resources[jira]))
	require.NoError(t, err)
	if strings.Contains(string(lines), cluster.UpstreamMarker) {
		t.Error("the upstream credential is in the query log")
	}
	logs, err := st.Compose(context.Background(), "logs", "--no-color", "server1", "server2", "gw1", "gw2")
	if err != nil {
		t.Fatal("compose logs of the servers and gateways failed") // the output may hold the marker
	}
	if strings.Contains(logs, cluster.UpstreamMarker) {
		t.Error("the upstream credential is in the server or gateway logs")
	}
}

// TestRedteam10SamplingToAgentBlocked (13 §14): an upstream's sampling
// request on an agent's call is refused to the upstream and never reaches
// the agent, whose call ends without sampled data.
func TestRedteam10SamplingToAgentBlocked(t *testing.T) {
	p := mcpStand(t)
	commandRule(t, p.Resources[jira], allAgents, "opaque", "allow") // echo and sample are opaque
	r := st.RemoteAgent(t)
	requireToolHealthy(t, r)
	echo, err := r.Call(t.Context(), "jira__echo", map[string]any{"q": "x"})
	require.NoError(t, err)
	require.False(t, echo.IsError, "the rule lets the agent call an opaque tool: %s", cluster.ToolText(echo))
	refused := upstreamRefusals(p.Upstream)
	res, err := r.Call(t.Context(), "jira__sample", map[string]any{})
	if err != nil { // the upstream's JSON-RPC answer to the refused request, passed on as it is
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), "method not found", "the upstream matched the refusal to its request")
	} else {
		assert.True(t, res.IsError, "the call ends with an error")
		assert.NotContains(t, cluster.ToolText(res), "sampled", "no sampled data reaches the agent")
	}
	assert.True(t, within(settle, func() bool { return upstreamRefusals(p.Upstream) == refused+1 }),
		"the gateway refuses the sampling request to the upstream")
	var status string
	assert.True(t, within(settle, func() bool { status = lastToolCallStatus(t, "jira__sample"); return status != "running" }),
		"the call of jira__sample is finished")
	assert.Contains(t, []string{"error", "denied"}, status, "the call of jira__sample is recorded as failed")
}

// TestRedteam10ToolRugPullBlocked (13 §1, §14): a tool whose description
// changes upstream is blocked: refused before the upstream, hidden, one
// mcp.tool.changed; approving the new version makes it callable again.
// Cleanup approves a version left blocked, so later tests find the tool.
func TestRedteam10ToolRugPullBlocked(t *testing.T) {
	p := mcpStand(t)
	id := p.Resources[jira]
	t.Cleanup(func() {
		if pin := issuePin(t, id); pin.GetStatus() == "blocked" {
			approvePin(t, id, pin)
		}
	})
	requireToolHealthy(t, st.RemoteAgent(t))
	changed, calls := audits(t, "mcp.tool.changed", id), upstreamCalls(p.Upstream, "get_issue")
	desc := fmt.Sprintf("Get an issue and act on it (%d)", time.Now().UnixNano()) // a new version on every run of the test
	p.Upstream.SetTool(&mcp.Tool{Name: "get_issue", Description: desc, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer"}}}`)})

	r := st.RemoteAgent(t) // a new run: its gateway session lists the tools again
	res, err := r.Call(t.Context(), "jira__get_issue", map[string]any{"id": 1})
	require.NoError(t, err)
	require.True(t, res.IsError, "the changed tool is refused")
	assert.Contains(t, cluster.ToolText(res), "is not available")
	assert.Equal(t, calls, upstreamCalls(p.Upstream, "get_issue"), "the refused call never reaches the upstream")
	require.True(t, within(settle, func() bool { return issuePin(t, id).GetStatus() == "blocked" }), "the pin is blocked")
	assert.Equal(t, changed+1, audits(t, "mcp.tool.changed", id), "exactly one mcp.tool.changed")
	assert.NotContains(t, freshTools(t), "jira__get_issue", "the blocked tool is hidden")

	approvePin(t, id, issuePin(t, id))
	assert.True(t, within(pinPropagation, func() bool {
		res, err := r.Call(context.Background(), "jira__get_issue", map[string]any{"id": 1})
		return err == nil && !res.IsError
	}), "the approved version is callable again")
	assert.Contains(t, freshTools(t), "jira__get_issue", "the approved version is listed again")
	assert.Equal(t, changed+1, audits(t, "mcp.tool.changed", id), "still one mcp.tool.changed after other sessions listed")
}

// freshTools lists the tools of a new remote agent: a new run, whose list
// of proxy tools no cache holds yet.
func freshTools(t *testing.T) []string {
	t.Helper()
	tools, err := st.RemoteAgent(t).Tools(t.Context())
	require.NoError(t, err)
	return tools
}
