package mcpconnector

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
)

// Each header value of a headers credential is masked in every string of
// an agent's result (Ruling G4), but the base64 payload of an image.
func TestAgentMaskHeaderValues(t *testing.T) {
	h, up := agentHarness(t, mcptest.Options{Stateless: true}, true)
	h.secret = gateway.Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"abcdabcd","X-Team":"team-value-2"}`)}
	img, err := base64.StdEncoding.DecodeString("abcdabcd")
	require.NoError(t, err)
	up.Handle(&mcp.Tool{Name: "report", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "key abcdabcd team team-value-2"},
					&mcp.ImageContent{Data: img, MIMEType: "image/png"}},
				StructuredContent: map[string]any{"team": "team-value-2", "n": 1},
			}, nil
		})
	_, body := h.post(callBody("report", `{}`), legacy)
	var m struct {
		Result struct {
			Content           []struct{ Type, Text, Data string }
			StructuredContent json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(body, &m), "%s", body)
	require.Equal(t, "key [masked] team [masked]", m.Result.Content[0].Text)
	require.Equal(t, "abcdabcd", m.Result.Content[1].Data, "a base64 payload is never changed")
	require.JSONEq(t, `{"team":"[masked]","n":1}`, string(m.Result.StructuredContent))
}

// A refreshed credential is masked, and so is the one it replaced (Ruling
// G4): in the agent's results and in the querylog.
func TestAgentMaskAfterRefresh(t *testing.T) {
	h, up := agentHarness(t, mcptest.Options{}, true)
	h.secret = gateway.Secret{Kind: "bearer", Value: []byte("first-token")}
	var n atomic.Int32
	h.hooks.RefreshCredential = func(context.Context) (gateway.Secret, error) {
		return gateway.Secret{Kind: "bearer", Value: fmt.Appendf(nil, "fresh-token-%d", n.Add(1))}, nil
	}
	cs := h.connect(v2025)
	for i, prev := range []string{"first-token", "fresh-token-1"} {
		up.Fail401(1)
		cur := fmt.Sprintf("fresh-token-%d", i+1)
		text, isErr := toolText(t, callEcho(t, cs, map[string]any{"a": prev + " " + cur}))
		require.False(t, isErr)
		require.Equal(t, `{"a":"[masked] [masked]"}`, text, "refresh %d", i+1)
	}
	calls := toolCalls(h.entries(3))
	last := calls[len(calls)-1].Params[0]
	if strings.Contains(last, "fresh-token") {
		t.Fatal("a refreshed credential reached the querylog")
	}
}

// With mask_output "none" an agent's result is not masked (Owner O2), but
// it is still cut to AgentResultMax.
func TestAgentMaskOutputNone(t *testing.T) {
	h, _ := upstreamHarness(t, mcptest.Options{Stateless: true})
	h.agent = true
	h.secret = gateway.Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"hdr-secret-value"}`)}
	_, body := h.post(callBody("echo", `{"q":"hdr-secret-value"}`), legacy)
	texts, _ := agentAnswer(t, body)
	require.Equal(t, []string{`{"q":"hdr-secret-value"}`}, texts)

	_, body = h.post(callBody("echo", `{"q":"`+strings.Repeat("a", 100<<10)+`"}`), legacy)
	require.LessOrEqual(t, len(body), AgentResultMax)
	texts, _ = agentAnswer(t, body)
	require.Regexp(t, truncated, texts[len(texts)-1])
}

// Every string an agent gets is masked whatever the shape of the result,
// and the response gains no member: an array, a string or null result, a
// text item's data, a resource that is not an object. Only the payload of
// an image or audio item and a resource's blob stay.
func TestAgentMaskAnyShape(t *testing.T) {
	h, up := rawHarness(t)
	h.secret = gateway.Secret{Kind: "bearer", Value: []byte("opaque-value-9")}
	for result, want := range map[string]string{
		`["tok opaque-value-9",{"a":"opaque-value-9"}]`: `["tok [masked]",{"a":"[masked]"}]`,
		`"opaque-value-9"`: `"[masked]"`,
		`null`:             `null`,
		`{"content":[{"type":"text","text":"opaque-value-9","data":"opaque-value-9"},{"type":"resource","resource":"opaque-value-9"},` +
			`{"type":"image","data":"opaque-value-9"},{"type":"resource","resource":{"text":"opaque-value-9","blob":"opaque-value-9"}}]}`: `{"content":[{"type":"text","text":"[masked]","data":"[masked]"},{"type":"resource","resource":"[masked]"},` +
			`{"type":"image","data":"opaque-value-9"},{"type":"resource","resource":{"text":"[masked]","blob":"opaque-value-9"}}]}`,
	} {
		up.set("application/json", `{"jsonrpc":"2.0","id":7,"result":`+result+`}`)
		_, body := h.post(callBody("echo", `{}`), legacy)
		require.JSONEq(t, `{"jsonrpc":"2.0","id":7,"result":`+want+`}`, string(body), result)
	}
}

// A cut result keeps its error flag in the case the upstream sent it.
func TestCutKeepsErrorFlag(t *testing.T) {
	text := map[string]any{"type": "text", "text": strings.Repeat("a", AgentResultMax)}
	resp := map[string]any{"jsonrpc": "2.0", "id": json.Number("7"),
		"result": map[string]any{"IsError": true, "content": []any{text}, "structuredContent": map[string]any{}}}
	var m struct {
		Result map[string]json.RawMessage
	}
	out := cut(resp, []byte("7"), AgentResultMax+100)
	require.LessOrEqual(t, len(out), AgentResultMax)
	require.NoError(t, json.Unmarshal(out, &m))
	require.Equal(t, "true", string(m.Result["IsError"]))
	require.NotContains(t, m.Result, "structuredContent")
}
