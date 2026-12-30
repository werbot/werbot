package mcpconnector

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// toolNames are the names of tools.
func toolNames(tools []*mcp.Tool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name
	}
	return out
}

// listNames lists the tools through cs.
func listNames(t *testing.T, cs *mcp.ClientSession) []string {
	res, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	return toolNames(res.Tools)
}

// issueSchema is the input schema of get_issue and delete_issue.
const issueSchema = `{"type":"object","properties":{"id":{"type":"integer"}}}`

func hashOf(t *testing.T, description, schema string) [32]byte {
	h, err := ToolHash(description, json.RawMessage(schema), nil)
	require.NoError(t, err)
	return h
}

var allTools = []string{"delete_issue", "echo", "get_issue", "sample"}

func TestToolsListPinsNewTools(t *testing.T) {
	h, _, e := policyHarness(t, mcptest.Options{}, permitAll)
	cs := h.connect(v2025)
	require.ElementsMatch(t, allTools, listNames(t, cs), "every new tool is pinned approved and visible")
	reports := e.reported()
	require.Len(t, reports, 1)
	byName := map[string]gateway.MCPTool{}
	for _, tl := range reports[0] {
		byName[tl.Name] = tl
	}
	require.ElementsMatch(t, allTools, slices.Collect(maps.Keys(byName)))
	require.Equal(t, hashOf(t, "Get an issue", issueSchema), byName["get_issue"].Hash)
	require.True(t, byName["get_issue"].ReadOnlyHint)
	require.False(t, byName["delete_issue"].ReadOnlyHint)

	e.publish()
	require.ElementsMatch(t, allTools, listNames(t, cs))
	require.Len(t, e.reported(), 1, "tools whose pin matches are not reported again")
}

func TestToolsListHidesDenied(t *testing.T) {
	h, _, _ := policyHarness(t, mcptest.Options{}, permitAll+`
@id("custom:p1:0")
forbid (principal, action, resource) when { context.tool like "delete_*" };`)
	require.ElementsMatch(t, []string{"echo", "get_issue", "sample"}, listNames(t, h.connect(v2025)))
}

// Ruling G3: the tools/list probe decides through the PDP only: no denial
// is recorded and no approval is requested for a hidden tool.
func TestToolsListNoDenialRecorded(t *testing.T) {
	h, _, e := policyHarness(t, mcptest.Options{}, permitAll+`
@id("custom:p1:0")
forbid (principal, action, resource) when { context.tool like "delete_*" };
@id("command:c1")
@obligation("approval")
forbid (principal, action, resource) when { context.tool == "echo" } unless { context.approval_granted };`)
	require.ElementsMatch(t, []string{"echo", "get_issue", "sample"}, listNames(t, h.connect(v2025)),
		"a tool behind an approval is listed")
	require.Empty(t, e.denied())
	require.Empty(t, e.approver.requested())
}

// Past the limit of approval requests the text of a call does not say that it was denied.
func TestRefusalOfTooManyApprovals(t *testing.T) {
	text, meta := refusal(dbproxy.Verdict{Message: gateway.ErrTooManyApprovals.Error()})
	require.Equal(t, "werbot: tool call not run: too many approval requests, try again in a minute", text)
	require.Nil(t, meta)
}

func TestToolsListShowsArgDependent(t *testing.T) {
	h, _, _ := policyHarness(t, mcptest.Options{}, permitAll+`
@id("custom:p1:0")
forbid (principal, action, resource) when { context.args has id && context.args.id == 1 };`)
	cs := h.connect(v2025)
	require.Contains(t, listNames(t, cs), "get_issue")
	text, isErr := toolText(t, callTool(t, cs, "get_issue", map[string]any{"id": 1}))
	require.True(t, isErr)
	require.True(t, strings.HasPrefix(text, "werbot: tool call denied: "), text)
	text, isErr = toolText(t, callTool(t, cs, "get_issue", map[string]any{"id": 2}))
	require.False(t, isErr)
	require.Equal(t, "issue", text)
}

func TestSchemaChangeBlocksTool(t *testing.T) {
	h, up, e := policyHarness(t, mcptest.Options{}, permitAll)
	cs := h.connect(v2025)
	listNames(t, cs)
	e.publish()
	old := hashOf(t, "Get an issue", issueSchema)
	require.Equal(t, old, e.pins["get_issue"].Hash)

	changed := `{"type":"object","properties":{"id":{"type":"string"}}}`
	up.SetTool(&mcp.Tool{Name: "get_issue", Description: "Get an issue", InputSchema: json.RawMessage(changed)})
	require.NotContains(t, listNames(t, cs), "get_issue", "a changed tool is hidden")
	last := e.reported()[len(e.reported())-1]
	require.Len(t, last, 1)
	require.Equal(t, hashOf(t, "Get an issue", changed), last[0].Hash)
	text, isErr := toolText(t, callTool(t, cs, "get_issue", map[string]any{"id": "1"}))
	require.True(t, isErr)
	require.Equal(t, "werbot: tool get_issue is not available", text)

	e.mu.Lock()
	e.rows["get_issue"] = gateway.MCPToolPin{Tool: "get_issue", Hash: last[0].Hash, Status: "approved"}
	e.mu.Unlock()
	e.publish()
	text, isErr = toolText(t, callTool(t, cs, "get_issue", map[string]any{"id": "1"}))
	require.False(t, isErr, text)
	require.Contains(t, listNames(t, cs), "get_issue")
}

func TestReportFailsClosed(t *testing.T) {
	h, up, e := policyHarness(t, mcptest.Options{}, permitAll)
	e.reportErr = errors.New("unavailable")
	for _, n := range []string{"get_issue", "echo"} {
		desc, schema := "Get an issue", issueSchema
		if n == "echo" {
			desc, schema = "Echo the arguments", `{"type":"object"}`
		}
		e.pins[n] = gateway.MCPToolPin{Tool: n, Hash: hashOf(t, desc, schema), Status: "approved"}
	}
	cs := h.connect(v2025)
	require.ElementsMatch(t, []string{"echo", "get_issue"}, listNames(t, cs), "new tools stay hidden")
	text, isErr := toolText(t, callTool(t, cs, "delete_issue", map[string]any{"id": 1}))
	require.True(t, isErr)
	require.Equal(t, "werbot: tool delete_issue is not available", text)
	text, isErr = toolText(t, callEcho(t, cs, map[string]any{"q": "x"}))
	require.False(t, isErr, text)
	for _, hit := range up.Hits() {
		require.NotContains(t, string(hit.Body), "delete_issue", "the upstream got the call of a new tool")
	}
}

func TestUnknownToolCall(t *testing.T) {
	h, up, _ := policyHarness(t, mcptest.Options{}, permitAll)
	cs := h.connect(v2025)
	text, isErr := toolText(t, callTool(t, cs, "nope", map[string]any{}))
	require.True(t, isErr)
	require.Equal(t, "werbot: tool nope is not available", text)
	var lists, calls int
	for _, hit := range up.Hits() {
		if strings.Contains(string(hit.Body), `"method":"tools/list"`) {
			lists++
			require.Contains(t, string(hit.Body), `"id":"werbot-1"`)
			require.NotEmpty(t, hit.Header.Get("Mcp-Session-Id"), "the gateway's list reuses the client's session")
		}
		if strings.Contains(string(hit.Body), `"method":"tools/call"`) {
			calls++
		}
	}
	require.Equal(t, 1, lists, "the gateway lists the tools once")
	require.Zero(t, calls)
}
