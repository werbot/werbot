package mcpconnector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
)

// legacy is the version header of a client before HeaderCheckFrom.
var legacy = map[string]string{"Mcp-Protocol-Version": v2025}

func TestClientTokenNeverForwarded(t *testing.T) {
	h, up := upstreamHarness(t, mcptest.Options{Stateless: true})
	h.secret = gateway.Secret{Kind: "bearer", Value: []byte("up-token")}
	status, _ := h.post(callBody("echo", `{}`), map[string]string{"Mcp-Protocol-Version": v2025,
		"Authorization": "Bearer client-token", "Cookie": "sid=1", "X-Custom": "1", "Mcp-Param-Region": "eu"})
	require.Equal(t, 200, status)
	hits := up.Hits()
	require.Len(t, hits, 1)
	hdr := hits[0].Header
	require.Equal(t, []string{"Bearer up-token"}, hdr.Values("Authorization"))
	require.Empty(t, hdr.Get("Cookie"))
	require.Empty(t, hdr.Get("X-Custom"))
	require.Equal(t, "eu", hdr.Get("Mcp-Param-Region"))
	allowed := append(slices.Clone(requestHeaders), "Authorization", "Mcp-Param-Region", "User-Agent", "Accept-Encoding", "Content-Length")
	for k := range hdr {
		require.Contains(t, allowed, k, "the upstream got header %q", k)
	}
}

func TestCredentialModes(t *testing.T) {
	for name, tc := range map[string]struct {
		secret gateway.Secret
		want   map[string]string // header → value; "" means absent
	}{
		"headers":   {gateway.Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"k","X-Team":"t"}`)}, map[string]string{"X-Api-Key": "k", "X-Team": "t", "Authorization": "", "X-Werbot-Assertion": ""}},
		"bearer":    {gateway.Secret{Kind: "bearer", Value: []byte("tok")}, map[string]string{"Authorization": "Bearer tok", "X-Werbot-Assertion": ""}},
		"assertion": {gateway.Secret{Kind: "assertion", Value: []byte("jwt")}, map[string]string{"X-Werbot-Assertion": "jwt", "Authorization": ""}},
		"none":      {gateway.Secret{}, map[string]string{"Authorization": "", "X-Werbot-Assertion": "", "X-Api-Key": ""}},
	} {
		h, up := upstreamHarness(t, mcptest.Options{Stateless: true})
		h.secret = tc.secret
		status, _ := h.post(callBody("echo", `{}`), legacy)
		require.Equal(t, 200, status, name)
		hits := up.Hits()
		require.Len(t, hits, 1, name)
		for k, v := range tc.want {
			require.Equal(t, v, hits[0].Header.Get(k), "%s: %s", name, k)
		}
	}
}

func TestUpstream401Refresh(t *testing.T) {
	for _, kind := range []string{"bearer", "assertion"} {
		t.Run(kind, func(t *testing.T) {
			h, up := upstreamHarness(t, mcptest.Options{})
			h.secret = gateway.Secret{Kind: kind, Value: []byte("old")}
			var refreshes atomic.Int32
			var refreshFails atomic.Bool
			h.hooks.RefreshCredential = func(context.Context) (gateway.Secret, error) {
				n := refreshes.Add(1)
				if refreshFails.Load() {
					return gateway.Secret{}, errors.New("mcp upstream not connected")
				}
				return gateway.Secret{Kind: kind, Value: fmt.Appendf(nil, "new-%d", n)}, nil
			}
			cs := h.connect(v2025)

			up.Fail401(1)
			_, isErr := toolText(t, callEcho(t, cs, map[string]any{}))
			require.False(t, isErr)
			require.EqualValues(t, 1, refreshes.Load())
			hits := up.Hits()
			last := hits[len(hits)-1].Header
			require.Equal(t, "new-1", strings.TrimPrefix(last.Get("Authorization")+last.Get("X-Werbot-Assertion"), "Bearer "))

			up.Fail401(2)
			text, isErr := toolText(t, callEcho(t, cs, map[string]any{}))
			require.True(t, isErr)
			require.Equal(t, "werbot: upstream rejected credentials", text)
			require.EqualValues(t, 2, refreshes.Load())

			refreshFails.Store(true)
			up.Fail401(1)
			text, isErr = toolText(t, callEcho(t, cs, map[string]any{}))
			require.True(t, isErr)
			require.Equal(t, "mcp upstream not connected", text)
		})
	}
}

func TestUpstream401HeadersNotRefreshed(t *testing.T) {
	h, up := upstreamHarness(t, mcptest.Options{Stateless: true})
	h.secret = gateway.Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"k"}`)}
	h.hooks.RefreshCredential = func(context.Context) (gateway.Secret, error) {
		t.Error("a headers credential is never refreshed")
		return gateway.Secret{}, nil
	}
	up.Fail401(1)
	status, _ := h.post(callBody("echo", `{}`), legacy)
	require.Equal(t, 401, status)
	require.Len(t, up.Hits(), 1)
}

func TestUpstreamDownToolIsError(t *testing.T) {
	h, up := upstreamHarness(t, mcptest.Options{})
	cs := h.connect(v2025)
	up.Down()
	text, isErr := toolText(t, callEcho(t, cs, map[string]any{}))
	require.True(t, isErr)
	require.True(t, strings.HasPrefix(text, "werbot: upstream unavailable: "), text)
	status, body := h.post(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, legacy)
	require.Equal(t, http.StatusBadGateway, status)
	require.Equal(t, -32603, rpcCode(t, body))
	require.Contains(t, string(body), `"werbot: upstream unavailable"`)

	up.Up()
	text, isErr = toolText(t, callEcho(t, cs, map[string]any{"a": 1}))
	require.False(t, isErr, text)
	require.JSONEq(t, `{"a":1}`, text)
}

func TestParamHeadersForwarded(t *testing.T) {
	h, up := upstreamHarness(t, mcptest.Options{Stateless: true})
	up.SetTool(&mcp.Tool{Name: "regional", InputSchema: json.RawMessage(
		`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`)})
	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"regional","arguments":{"region":"us"},` +
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"` + v2026 + `","io.modelcontextprotocol/clientCapabilities":{},` +
		`"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"}}}}`
	hdr := map[string]string{"Mcp-Protocol-Version": v2026, "Mcp-Method": "tools/call", "Mcp-Name": "regional"}

	hdr["Mcp-Param-Region"] = "eu"
	_, out := h.post(body, hdr)
	require.Contains(t, string(out), fmt.Sprint(mcp.CodeHeaderMismatch), "a compliant upstream refuses the mismatch")
	require.Equal(t, "eu", up.Hits()[0].Header.Get("Mcp-Param-Region"), "Mcp-Param-* is forwarded as sent")

	hdr["Mcp-Param-Region"] = "us"
	status, out := h.post(body, hdr)
	require.Equal(t, 200, status, "%s", out)
	require.NotContains(t, string(out), fmt.Sprint(mcp.CodeHeaderMismatch))
}
