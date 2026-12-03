package mcpconnector

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// Hot-path budgets (C §1.7): ParseMessage of a 1 KiB tools/call, and what
// the gateway adds to a repeated tools/call of a warm session.
const (
	budgetParse   = 30 * time.Microsecond
	budgetCallP50 = 500 * time.Microsecond
	budgetCallP99 = 2 * time.Millisecond

	hotWarmup  = 200
	hotSamples = 3000
)

// echoCall is the repeated tools/call of the budget.
var echoCall = callBody("echo", `{"q":"x","n":[1,2,3]}`)

// allowPDP allows every operation of a profile with rules, so every call
// is decided.
type allowPDP struct{}

func (allowPDP) Decide(gateway.AccessRequest) gateway.Decision {
	return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
}

func (allowPDP) Version() string { return "v1" }

func (allowPDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true}
}

// toolCallBench is a gateway session of a person with rules in front of an
// in-process upstream, and a direct client of that upstream.
type toolCallBench struct {
	h        *harness
	gw       *http.Client // one connection: one warm session
	direct   *http.Client
	upstream string
}

func newToolCallBench(tb testing.TB) *toolCallBench {
	_, handler := mcptest.NewHandler(mcptest.Options{Stateless: true, JSONResponse: true})
	srv := httptest.NewTLSServer(handler)
	tb.Cleanup(srv.Close)
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	h := newHarness(tb, srv.URL+"/mcp", caPEM)
	h.hooks = gateway.SessionHooks{PDP: allowPDP{},
		ReportMCPTools: func(_ context.Context, tools []gateway.MCPTool) ([]gateway.MCPToolPin, error) {
			pins := make([]gateway.MCPToolPin, len(tools))
			for i, t := range tools {
				pins[i] = gateway.MCPToolPin{Tool: t.Name, Hash: t.Hash, Status: pinApproved}
			}
			return pins, nil
		}}
	direct, err := newClient(h.session(nil).Dial, h.cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(direct.CloseIdleConnections)
	return &toolCallBench{h: h, gw: h.client(), direct: direct, upstream: srv.URL + "/mcp"}
}

// call times one echo call through c to url.
func (b *toolCallBench) call(tb testing.TB, c *http.Client, url string) time.Duration {
	req, err := http.NewRequestWithContext(tb.Context(), http.MethodPost, url, strings.NewReader(echoCall))
	if err != nil {
		tb.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	start := time.Now()
	res, err := c.Do(req)
	if err != nil {
		tb.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	d := time.Since(start)
	if err != nil || res.StatusCode != http.StatusOK || strings.Contains(string(body), `"isError":true`) {
		tb.Fatalf("echo: %d %s %v", res.StatusCode, body, err)
	}
	return d
}

// added interleaves n direct and gateway calls and returns the p50 and p99
// the gateway adds, and a line for the log.
func (b *toolCallBench) added(tb testing.TB, n int) (p50, p99 time.Duration, line string) {
	d, g := make([]time.Duration, 0, n), make([]time.Duration, 0, n)
	for range n {
		d = append(d, b.call(tb, b.direct, b.upstream))
		g = append(g, b.call(tb, b.gw, endpoint))
	}
	p50, p99 = hotpath.Pct(g, 50)-hotpath.Pct(d, 50), hotpath.Pct(g, 99)-hotpath.Pct(d, 99)
	return p50, p99, fmt.Sprintf("added p50 %v p99 %v (budget %v, %v; direct p50 %v p99 %v)",
		p50, p99, budgetCallP50, budgetCallP99, hotpath.Pct(d, 50), hotpath.Pct(d, 99))
}

// overheadObserved reports whether the session's Guard observed
// werbot_gateway_query_overhead_seconds{type="mcp"}.
func (b *toolCallBench) overheadObserved() bool {
	rec := httptest.NewRecorder()
	b.h.reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return strings.Contains(rec.Body.String(), `werbot_gateway_query_overhead_seconds_count{type="mcp"}`)
}

// BenchmarkMCPToolCall repeats echo through a warm gateway session and
// straight to the upstream, interleaved; it reports the added p50 and p99.
// TestHotPathMCPToolCall holds the budget.
func BenchmarkMCPToolCall(b *testing.B) {
	tc := newToolCallBench(b)
	for range hotWarmup {
		tc.call(b, tc.gw, endpoint)
	}
	var d, g []time.Duration
	b.ReportAllocs()
	for b.Loop() {
		d = append(d, tc.call(b, tc.direct, tc.upstream))
		g = append(g, tc.call(b, tc.gw, endpoint))
	}
	b.ReportMetric(float64(hotpath.Pct(g, 50)-hotpath.Pct(d, 50))/1e3, "added-p50-µs")
	b.ReportMetric(float64(hotpath.Pct(g, 99)-hotpath.Pct(d, 99))/1e3, "added-p99-µs")
	if !tc.overheadObserved() {
		b.Fatal(`werbot_gateway_query_overhead_seconds{type="mcp"} was not observed`)
	}
}

// TestHotPathParseMessage holds BenchmarkParseMessage at budgetParse per
// message in one of hotpath.Attempts attempts. It runs only with
// HOT_BUDGET=1 (make bench-hot) and alone.
func TestHotPathParseMessage(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	hotpath.BestOf(t, func() (bool, string) {
		per := time.Duration(testing.Benchmark(BenchmarkParseMessage).NsPerOp())
		return per <= budgetParse, "ParseMessage " + per.String() + "/op"
	})
}

// TestHotPathMCPToolCall holds what the gateway adds to a repeated
// tools/call at budgetCallP50 and budgetCallP99 over hotSamples
// interleaved calls, in one of hotpath.Attempts attempts. It runs only with
// HOT_BUDGET=1 (make bench-hot) and alone.
func TestHotPathMCPToolCall(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	tc := newToolCallBench(t)
	hotpath.BestOf(t, func() (bool, string) {
		tc.added(t, hotWarmup)
		p50, p99, line := tc.added(t, hotSamples)
		return p50 <= budgetCallP50 && p99 <= budgetCallP99, line
	})
	if !tc.overheadObserved() {
		t.Error(`werbot_gateway_query_overhead_seconds{type="mcp"} was not observed`)
	}
}
