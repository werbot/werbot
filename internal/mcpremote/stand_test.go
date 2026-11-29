package mcpremote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// stand is the endpoint on an httptest server with fakes behind it.
type stand struct {
	srv     *httptest.Server
	ep      *Endpoint
	token   Token
	verify  *fakeVerifier
	runs    *fakeRuns
	dialer  *fakeDialer
	api     *fakeAPI
	metrics *metrics.Registry

	mu      sync.Mutex
	allowed []string // the keys Allow saw, with limit and window
	allow   func() (bool, error)
}

func newStand(t testing.TB, pipe func() *testPipe) *stand {
	t.Helper()
	s := &stand{token: validToken(), runs: &fakeRuns{run: RunInfo{RunID: uuid.New(), Role: "member"}},
		dialer: newFakeDialer(pipe), api: &fakeAPI{callID: uuid.New()}, metrics: metrics.NewRegistry(),
		allow: func() (bool, error) { return true, nil }}
	s.verify = &fakeVerifier{tokens: map[string]Token{rawGood: s.token}}
	cfg := Config{PublicURL: publicURL, WebURL: webURL, Metrics: s.metrics,
		Allow: func(_ context.Context, key string, limit int, window time.Duration) (bool, error) {
			s.mu.Lock()
			s.allowed = append(s.allowed, fmt.Sprintf("%s %d %s", key, limit, window))
			f := s.allow
			s.mu.Unlock()
			return f()
		}}
	s.ep = Handler(cfg, s.verify, s.runs, s.dialer, mcpserver.AgentAPI{Resources: s.api, Requests: s.api, Agents: s.api}, slog.New(slog.DiscardHandler))
	s.srv = httptest.NewServer(s.ep)
	t.Cleanup(func() { s.srv.Close(); _ = s.ep.Close() })
	return s
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// bearerClient adds the Bearer token to every request.
type bearerClient struct {
	token string
	next  http.RoundTripper
}

func (c bearerClient) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+c.token)
	return c.next.RoundTrip(r)
}

// client connects a go-sdk client of version (2026-07-28 when "") to the
// stand with rawGood.
func (s *stand) client(t testing.TB, version string) *mcp.ClientSession {
	t.Helper()
	tr := &mcp.StreamableClientTransport{Endpoint: s.srv.URL, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearerClient{rawGood, http.DefaultTransport}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil).
		Connect(context.Background(), tr, &mcp.ClientSessionOptions{ProtocolVersion: version})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// call is one raw /mcp request.
type call struct {
	method string            // HTTP method; "" is POST
	header map[string]string // on top of the JSON and Bearer defaults
	body   string
	ctx    context.Context
}

// reply is a read /mcp response.
type reply struct {
	StatusCode int
	Header     http.Header
	body       []byte
}

// do sends c with the go-sdk's Accept and Content-Type and rawGood
// (an "Authorization" of "" in c.header drops it).
func (s *stand) do(t testing.TB, c call) reply {
	t.Helper()
	if c.method == "" {
		c.method = http.MethodPost
	}
	if c.ctx == nil {
		c.ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(c.ctx, c.method, s.srv.URL, strings.NewReader(c.body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+rawGood)
	for k, v := range c.header {
		req.Header.Set(k, v)
		if v == "" {
			req.Header.Del(k)
		}
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return reply{StatusCode: res.StatusCode, Header: res.Header, body: b}
}

// rpc is the JSON-RPC answer of res.
func rpc(t testing.TB, res reply) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(res.body), &m), string(res.body))
	return m
}

// newCall is a 2026-07-28 tools/call of tool with args: the body and the
// headers the go-sdk client sends.
func newCall(id int, tool string, args map[string]any) call {
	body := jsonString(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{
		"name": tool, "arguments": args, "_meta": map[string]any{
			mcp.MetaKeyProtocolVersion: ProtocolVersion, mcp.MetaKeyClientInfo: map[string]any{"name": "claude-code", "version": "1.0"},
			mcp.MetaKeyClientCapabilities: map[string]any{}}}})
	return call{body: body, header: map[string]string{"Mcp-Protocol-Version": ProtocolVersion, "Mcp-Method": "tools/call", "Mcp-Name": tool}}
}

// legacyCall is a 2025-11-25 tools/call of run_status without Mcp-Method
// and Mcp-Name.
func legacyCall(id int) call {
	body := jsonString(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "run_status", "arguments": map[string]any{}}})
	return call{body: body, header: map[string]string{"Mcp-Protocol-Version": "2025-11-25"}}
}
