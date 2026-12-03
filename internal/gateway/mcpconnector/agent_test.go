package mcpconnector

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
)

// agentHarness is upstreamHarness for an agent (agent) or a person, with
// the session's output masked (mask_output "agents").
func agentHarness(t *testing.T, opts mcptest.Options, agent bool) (*harness, *mcptest.Upstream) {
	h, up := upstreamHarness(t, opts)
	h.agent = agent
	h.hooks.Mask = func(b []byte) []byte { return b }
	return h, up
}

// sampler is client options whose sampling and elicitation handlers count
// their calls in n.
func sampler(n *atomic.Int32) *mcp.ClientOptions {
	return &mcp.ClientOptions{
		CreateMessageHandler: func(context.Context, *mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) { //nolint:staticcheck // the gateway must block deprecated sampling too
			n.Add(1)
			return &mcp.CreateMessageResult{Model: "m", Role: "assistant", Content: &mcp.TextContent{Text: "ok"}}, nil //nolint:staticcheck // as above
		},
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			n.Add(1)
			return &mcp.ElicitResult{Action: "decline"}, nil
		},
	}
}

// callSample calls the sample tool through cs.
func callSample(t *testing.T, cs *mcp.ClientSession) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return cs.CallTool(ctx, &mcp.CallToolParams{Name: "sample", Arguments: map[string]any{}})
}

// refusals are the bodies of the JSON-RPC error responses the upstream got.
func refusals(up *mcptest.Upstream) []string {
	var out []string
	for _, hit := range up.Hits() {
		if hit.Method == http.MethodPost && strings.Contains(string(hit.Body), `"error":`) {
			out = append(out, string(hit.Body))
		}
	}
	return out
}

// agentAnswer reads an agent's answer: one JSON tool result.
func agentAnswer(t *testing.T, body []byte) (texts []string, isError bool) {
	var m struct {
		Result struct {
			Content []struct{ Type, Text string }
			IsError bool
		}
	}
	require.NoError(t, json.Unmarshal(body, &m), "an agent gets one JSON message: %.200s", body)
	for _, c := range m.Result.Content {
		texts = append(texts, c.Text)
	}
	return texts, m.Result.IsError
}

func TestAgentSamplingBlocked(t *testing.T) {
	for _, agent := range []bool{true, false} {
		h, up := agentHarness(t, mcptest.Options{}, agent)
		var asked atomic.Int32
		res, err := callSample(t, h.connectWith(v2025, sampler(&asked)))
		if !agent {
			require.NoError(t, err)
			text, isErr := toolText(t, res)
			require.Equal(t, "sampled", text)
			require.False(t, isErr)
			require.EqualValues(t, 1, asked.Load(), "a person's client gets the request")
			require.Empty(t, refusals(up))
			continue
		}
		require.Error(t, err, "the agent gets the call's final answer")
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.Contains(t, err.Error(), "method not found", "the upstream matched the refusal to its request id")
		require.Zero(t, asked.Load(), "the request never reaches the agent")
		got := refusals(up)
		require.Len(t, got, 1)
		var m struct {
			ID    json.RawMessage
			Error struct {
				Code    int
				Message string
			}
		}
		require.NoError(t, json.Unmarshal([]byte(got[0]), &m))
		require.NotEqual(t, "null", string(m.ID))
		require.Equal(t, -32601, m.Error.Code)
		require.Equal(t, "werbot: sampling and elicitation are blocked for agents", m.Error.Message)
	}
}

func TestAgentCapabilitiesStripped(t *testing.T) {
	for _, agent := range []bool{true, false} {
		h, up := agentHarness(t, mcptest.Options{}, agent)
		var asked atomic.Int32
		h.connectWith(v2025, sampler(&asked))
		var init struct {
			Method string
			Params struct{ Capabilities map[string]json.RawMessage }
		}
		require.NoError(t, json.Unmarshal(up.Hits()[0].Body, &init))
		require.Equal(t, "initialize", init.Method)
		for _, k := range []string{"sampling", "elicitation", "roots"} {
			_, ok := init.Params.Capabilities[k]
			require.Equal(t, !agent, ok, "agent %v: %s", agent, k)
		}
	}

	h, up := agentHarness(t, mcptest.Options{Stateless: true}, true)
	caps := `{"sampling":{},"Roots":{"listChanged":true},"elicitation":{},"experimental":{"x":{}}}`
	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{"a":1},` +
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"` + v2026 + `","io.modelcontextprotocol/clientCapabilities":` + caps + `,` +
		`"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"}}}}`
	status, out := h.post(body, map[string]string{"Mcp-Protocol-Version": v2026, "Mcp-Method": "tools/call", "Mcp-Name": "echo"})
	require.Equal(t, 200, status, "%s", out)
	var call struct {
		Params struct {
			Arguments json.RawMessage
			Meta      map[string]json.RawMessage `json:"_meta"`
		}
	}
	require.NoError(t, json.Unmarshal(up.Hits()[0].Body, &call))
	require.JSONEq(t, `{"experimental":{"x":{}}}`, string(call.Params.Meta[mcp.MetaKeyClientCapabilities]),
		"_meta capabilities lose sampling, elicitation and roots in any case")
	require.JSONEq(t, `{"a":1}`, string(call.Params.Arguments))
}

func TestAgentInputRequired(t *testing.T) {
	for _, agent := range []bool{true, false} {
		h, _ := agentHarness(t, mcptest.Options{Stateless: true}, agent)
		var asked atomic.Int32
		res, err := callSample(t, h.connectWith(v2026, sampler(&asked)))
		require.NoError(t, err)
		text, isErr := toolText(t, res)
		if agent {
			require.True(t, isErr)
			require.Equal(t, "werbot: input requests are blocked for agents", text)
			require.Zero(t, asked.Load())
			continue
		}
		require.False(t, isErr)
		require.Equal(t, "sampled", text, "a person's client answers the input request")
		require.EqualValues(t, 1, asked.Load())
	}
}

func TestAgentMethodsLimited(t *testing.T) {
	requests := []string{"resources/read", "prompts/get", "resources/list", "logging/setLevel"}
	for _, agent := range []bool{true, false} {
		h, up := agentHarness(t, mcptest.Options{Stateless: true}, agent)
		for _, method := range requests {
			status, body := h.post(`{"jsonrpc":"2.0","id":5,"method":"`+method+`","params":{"uri":"x","name":"x","level":"info"}}`, legacy)
			if agent {
				require.Equal(t, http.StatusOK, status, method)
				require.Equal(t, -32601, rpcCode(t, body), method)
				require.Contains(t, string(body), `"werbot: method not allowed for agents"`, method)
			}
		}
		for _, msg := range []string{`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`, `{"jsonrpc":"2.0","id":"s1","result":{}}`} {
			status, body := h.post(msg, legacy)
			if agent {
				require.Equal(t, http.StatusBadRequest, status, msg)
				require.Equal(t, -32601, rpcCode(t, body), msg)
			}
		}
		status, hdr := h.send(http.MethodGet, "/mcp", map[string]string{"Accept": "text/event-stream"})
		if agent {
			require.Equal(t, http.StatusMethodNotAllowed, status)
			require.Equal(t, "POST, DELETE", hdr.Get("Allow"))
			require.Empty(t, up.Hits(), "a refused message never reaches the upstream")
			continue
		}
		require.Len(t, up.Hits(), len(requests)+3, "a person's messages pass")
		require.Equal(t, http.MethodGet, up.Hits()[len(requests)+2].Method)
	}
}

var truncated = regexp.MustCompile(`^\[truncated: \d+ bytes\]$`)

func TestAgentResultMaskedAndTruncated(t *testing.T) {
	big := strings.Repeat("a", 200<<10)
	for _, opts := range []mcptest.Options{{Stateless: true}, {Stateless: true, JSONResponse: true}} {
		h, _ := agentHarness(t, opts, true)
		h.secret = gateway.Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"hdr-secret-value"}`)}
		_, body := h.post(callBody("echo", `{"q":"key hdr-secret-value end"}`), legacy)
		if strings.Contains(string(body), "hdr-secret-value") {
			t.Fatal("a header value reached the agent")
		}
		texts, _ := agentAnswer(t, body)
		require.Equal(t, []string{`{"q":"key [masked] end"}`}, texts)

		status, body := h.post(callBody("echo", `{"q":"`+big+`"}`), legacy)
		require.Equal(t, http.StatusOK, status)
		require.LessOrEqual(t, len(body), AgentResultMax)
		texts, isErr := agentAnswer(t, body)
		require.False(t, isErr)
		require.Len(t, texts, 2)
		require.True(t, strings.HasPrefix(`{"q":"`+big, texts[0]), "the text is cut, not changed")
		require.Greater(t, len(texts[0]), AgentResultMax-200, "the cut text fills the budget")
		require.Regexp(t, truncated, texts[1])

		person, _ := agentHarness(t, opts, false)
		_, body = person.post(callBody("echo", `{"q":"`+big+`"}`), legacy)
		require.Contains(t, string(body), big, "a person's answer is unchanged")
	}
}

func TestAgentResultTooLarge(t *testing.T) {
	h, up := agentHarness(t, mcptest.Options{Stateless: true}, true)
	up.Handle(&mcp.Tool{Name: "big", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("b", 9<<20)}}}, nil
		})
	status, body := h.post(callBody("big", `{}`), legacy)
	require.Equal(t, http.StatusOK, status)
	texts, isErr := agentAnswer(t, body)
	require.True(t, isErr)
	require.Equal(t, []string{"werbot: result too large"}, texts)
}

// A 404 of an upstream that lost the session reaches an agent's client
// bare, so it knows the session is gone (go-sdk: ErrSessionMissing).
func TestAgentSessionLost(t *testing.T) {
	h, up := agentHarness(t, mcptest.Options{}, true)
	cs := h.connect(v2025)
	client, err := newClient(h.session(nil).Dial, h.cfg)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, up.URL, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Mcp-Session-Id", cs.ID())
	res, err := client.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	client.CloseIdleConnections()

	_, err = callSample(t, cs)
	require.ErrorIs(t, err, mcp.ErrSessionMissing)
}
