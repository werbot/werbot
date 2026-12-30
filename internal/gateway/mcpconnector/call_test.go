package mcpconnector

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// callTool calls tool with args on cs.
func callTool(t *testing.T, cs *mcp.ClientSession, tool string, args any) *mcp.CallToolResult {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(t, err)
	return res
}

// entries waits for n querylog lines and returns them.
func (h *harness) entries(n int) []dbproxy.Entry {
	require.Eventually(h.t, func() bool { return h.rec.Len() >= n }, 2*time.Second, 5*time.Millisecond)
	return h.rec.Entries()
}

// toolCalls are the querylog lines of tool calls among es.
func toolCalls(es []dbproxy.Entry) []dbproxy.Entry {
	var out []dbproxy.Entry
	for _, e := range es {
		if e.Kind == "tool_call" {
			out = append(out, e)
		}
	}
	return out
}

// callLines waits for the querylog lines of n tool calls and returns them.
// A line is written after its answer, and the next call may come on another
// stream (session): wait for a call's line before the next call to keep
// their order.
func (h *harness) callLines(n int) []dbproxy.Entry {
	require.Eventually(h.t, func() bool { return len(toolCalls(h.rec.Entries())) >= n }, 2*time.Second, 5*time.Millisecond)
	return toolCalls(h.rec.Entries())
}

// deleteCalls counts the tools/call requests of delete_issue the upstream got.
func deleteCalls(up *mcptest.Upstream) int {
	n := 0
	for _, hit := range up.Hits() {
		if strings.Contains(string(hit.Body), `"method":"tools/call"`) && strings.Contains(string(hit.Body), `"name":"delete_issue"`) {
			n++
		}
	}
	return n
}

func TestCallHiddenToolDenied(t *testing.T) {
	h, up, e := policyHarness(t, mcptest.Options{}, permitAll+`
@id("custom:p1:0")
forbid (principal, action, resource) when { context.tool like "delete_*" };`)
	cs := h.connect(v2025)
	text, isErr := toolText(t, callTool(t, cs, "delete_issue", map[string]any{"id": 1}))
	require.True(t, isErr)
	require.True(t, strings.HasPrefix(text, "werbot: tool call denied: "), text)
	require.Zero(t, deleteCalls(up))
	calls := toolCalls(h.entries(2))
	require.Len(t, calls, 1)
	require.Equal(t, "delete_issue", calls[0].Text)
	require.Equal(t, "deny", calls[0].Decision)
	require.Equal(t, []string{"custom:p1:0"}, calls[0].PolicyIDs)
	require.Len(t, e.denied(), 1)
	require.Equal(t, "delete_issue", e.denied()[0].Command, "the denial's target is the tool")
}

// approvalPolicy asks for an approval of a call whose classes contain class.
func approvalPolicy(class string) string {
	return permitAll + `
@id("command:c1")
@obligation("approval")
forbid (principal, action in [Werbot::Action::"mcp.call"], resource) when { context.classes.containsAny(["` + class + `"]) } unless { context.approval_granted };`
}

func TestToolCallApprovalRerun(t *testing.T) {
	h, up, e := policyHarness(t, mcptest.Options{}, approvalPolicy("destructive"))
	h.cfg.ToolClasses = []*mcpv1.ToolClassRule{{Pattern: "delete_*", Classes: []string{"destructive"}}}
	cs := h.connect(v2025)
	res := callTool(t, cs, "delete_issue", map[string]any{"id": 1})
	text, isErr := toolText(t, res)
	require.True(t, isErr)
	require.Equal(t, "werbot: approval required ap-1: https://werbot.test/approvals/ap-1; rerun after approval", text)
	require.Equal(t, "ap-1", res.Meta["com.werbot/approval_id"])
	require.Equal(t, "https://werbot.test/approvals/ap-1", res.Meta["com.werbot/approval_url"])
	require.Zero(t, deleteCalls(up))
	h.callLines(1)

	e.approver.approve("ap-1")
	text, isErr = toolText(t, callTool(t, cs, "delete_issue", map[string]any{"id": 1}))
	require.False(t, isErr, text)
	require.Equal(t, "deleted", text)
	require.Equal(t, 1, deleteCalls(up))
	h.callLines(2)

	res = callTool(t, cs, "delete_issue", map[string]any{"id": 2})
	text, isErr = toolText(t, res)
	require.True(t, isErr)
	require.Contains(t, text, "werbot: approval required ap-2: ")
	require.Equal(t, 1, deleteCalls(up), "other arguments need a new approval")
	decisions := []string{}
	for _, c := range h.callLines(3) {
		decisions = append(decisions, c.Decision)
	}
	require.Equal(t, []string{"approval", "allow", "approval"}, decisions)
}

// Ruling C7: the approval text of a tool call is the tool and its canonical
// arguments, without a database line.
func TestToolCallApprovalTextOpaque(t *testing.T) {
	h, _, e := policyHarness(t, mcptest.Options{Stateless: true}, approvalPolicy("opaque"))
	status, _ := h.post(callBody("echo", ` { "id" : 1 , "b":[true, 1.50, "<&>"] } `), nil)
	require.Equal(t, 200, status)
	require.Equal(t, []string{`echo {"b":[true,1.50,"<&>"],"id":1}`}, e.approver.requested())
}

func TestToolCallLog(t *testing.T) {
	const secret = "up-secret-token-4c1d"
	h, _, _ := policyHarness(t, mcptest.Options{Stateless: true}, permitAll)
	h.secret = gateway.Secret{Kind: "bearer", Value: []byte(secret)}
	status, body := h.post(callBody("echo", `{"q":"x","password":"p","o":{"api_key":"k"},"s":"`+secret+`"}`), nil)
	require.Equal(t, 200, status)
	h.callLines(1)
	big := `{"q":"` + strings.Repeat("x", 10<<10) + `"}`
	status, _ = h.post(callBody("echo", big), nil)
	require.Equal(t, 200, status)
	h.callLines(2)
	status, _ = h.post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	require.Equal(t, 202, status)
	status, _ = h.post(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}`, nil)
	require.Equal(t, 200, status)

	es := h.entries(3) // the queue is ordered: a line of the notification would come before the list's
	require.Len(t, es, 3, "%+v", es)
	call := es[0]
	require.Equal(t, "tool_call", call.Kind)
	require.Equal(t, "echo", call.Text)
	require.Equal(t, []string{`{"o":{"api_key":"[masked]"},"password":"[masked]","q":"x","s":"[masked]"}`}, call.Params)
	require.Equal(t, []string{"opaque"}, call.Classes)
	require.Equal(t, "allow", call.Decision)
	require.Equal(t, int64(len(body)), call.Bytes)
	require.Positive(t, call.DurationUS)
	require.Len(t, es[1].Params[0], MaxLoggedArgs)
	require.Equal(t, dbproxy.Entry{T: es[2].T, Kind: "request", Text: "tools/list", Decision: "allow"}, es[2])
}

func TestArgsInvalid(t *testing.T) {
	h, up, _ := policyHarness(t, mcptest.Options{Stateless: true}, permitAll)
	deep := strings.Repeat(`{"a":`, 8) + `{}` + strings.Repeat(`}`, 8)
	params := func(p string) string { return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":` + p + `}` }
	for req, msg := range map[string]string{
		callBody("echo", deep):                                       "arguments are nested too deeply",
		callBody("echo", `[]`):                                       "arguments must be a JSON object",
		callBody("echo", `1`):                                        "arguments must be a JSON object",
		params(`{"name":"echo","Arguments":{"q":1}}`):                "params name and arguments must be lowercase",
		params(`{"name":"echo","arguments":{},"ARGUMENTS":{"q":1}}`): "duplicate key",
		params(`{"Name":"echo","arguments":{}}`):                     "params name and arguments must be lowercase",
		params(`{"name":"echo","argumentſ":{"q":1}}`):                "params name and arguments must be lowercase",
	} {
		args := req
		status, body := h.post(req, nil)
		require.Equal(t, 400, status, args)
		var m struct {
			Error struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(body, &m))
		require.Equal(t, -32602, m.Error.Code, args)
		require.Equal(t, msg, m.Error.Message, args)
	}
	require.Empty(t, up.Hits(), "a call with invalid arguments reached the upstream")
}

// TestRequestLogDropsFull: the querylog line of a request whose method is
// over the journal cut keeps no whole copy of it.
func TestRequestLogDropsFull(t *testing.T) {
	h, _, _ := policyHarness(t, mcptest.Options{Stateless: true}, permitAll)
	h.post(`{"jsonrpc":"2.0","id":3,"method":"`+strings.Repeat("m", 5000)+`"}`, nil) // the upstream refuses it; the line is written first
	es := h.entries(1)
	require.Equal(t, "request", es[0].Kind)
	require.Empty(t, es[0].Full)
}
