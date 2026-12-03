package app

import (
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// proxyCallOverhead times n repeated calls of the proxy tool jira__echo of
// a warm run (/mcp of replica B, the gateway, the upstream) and n direct
// calls of echo on the upstream, interleaved, and returns what the proxy
// adds to the p99 (spec 13 §4.1: a repeated tool call through remote MCP).
func proxyCallOverhead(t *testing.T, m *mcpClient, direct *mcp.ClientSession, n int) time.Duration {
	t.Helper()
	args := map[string]any{"q": "hi"}
	via, own := make([]time.Duration, n), make([]time.Duration, n)
	for i := range n {
		start := time.Now()
		res := m.call(t, "jira__echo", args)
		via[i] = time.Since(start)
		require.False(t, res.IsError, toolText(res))
		start = time.Now()
		res = callTool(t, direct, "echo", args)
		own[i] = time.Since(start)
		require.False(t, res.IsError, toolText(res))
	}
	t.Logf("p50 %v over %v, p99 %v over %v", hotpath.Pct(via, 50), hotpath.Pct(own, 50), hotpath.Pct(via, 99), hotpath.Pct(own, 99))
	return hotpath.Pct(via, 99) - hotpath.Pct(own, 99)
}

// TestHotPathProxyToolCallWarm holds the 10 ms budget of a repeated proxy
// tool call of a warm run through /mcp over a direct call of the upstream
// tool, best of 3; it runs only with HOT_BUDGET=1 and alone. The e2e stack
// needs a *testing.T, so the budget has no Benchmark of its own (as
// TestHotPathRemoteDBQueryWarm).
func TestHotPathProxyToolCallWarm(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	s, _, r := remoteStack(t)
	_, h := mcptest.NewHandler(mcptest.Options{})
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	cfg := &mcpv1.Config{Url: srv.URL + "/mcp", CaPem: certPEM(srv),
		ToolClasses: []*mcpv1.ToolClassRule{{Pattern: "echo", Classes: []string{"read"}}}} // an agent's read tool
	_, port := s.addJira(t, s.gatewayID, cfg)
	s.resourceReady(t, "jira")
	s.listsTools(t, port, "echo", "") // a person's list pins the tools
	direct := mcpConnect(t, cfg.GetUrl(), srv.Client())
	t.Cleanup(func() { _ = direct.Close() })
	hotpath.BestOf(t, func() (bool, string) {
		c := r.connect(t)                             // a client session per attempt: each makes fewer calls than its 600 a minute
		proxyCallOverhead(t, c.mcpClient, direct, 20) // the run, its warm session and the connections
		d := proxyCallOverhead(t, c.mcpClient, direct, 300)
		return d <= 10*time.Millisecond, fmt.Sprintf("added p99 %v", d)
	})
}
