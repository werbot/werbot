package mcpserver

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

func (a *fakeAPI) ListProxyTools(context.Context, *connect.Request[werbotv1.ListProxyToolsRequest]) (*connect.Response[werbotv1.ListProxyToolsResponse], error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.proxyLists++
	return connect.NewResponse(&werbotv1.ListProxyToolsResponse{Tools: a.proxyTools}), nil
}

// jiraTools are proxy tools of the resource jira, of class opaque.
func jiraTools(names ...string) []*werbotv1.ProxyTool {
	out := make([]*werbotv1.ProxyTool, len(names))
	for i, n := range names {
		out[i] = &werbotv1.ProxyTool{Resource: "jira", Name: n, InputSchemaJson: `{"type":"object"}`, Classes: []string{"opaque"}}
	}
	return out
}

// upstream is an MCP server on 127.0.0.1 behind the gateway streams of a
// proxyBackend: echo answers "echo: <text>", approve and deny answer the
// gateway's approval and denial texts, wait answers after a second. It
// counts the GET requests it serves.
type upstream struct {
	srv  *httptest.Server
	gets atomic.Int32
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "jira"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in map[string]any) (*mcp.CallToolResult, any, error) {
		text, _ := in["text"].(string)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo: " + text}}}, nil, nil
	})
	mcp.AddTool(s, &mcp.Tool{Name: "wait"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		select { // the upstream keeps a canceled call running for a while
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "waited"}}}, nil, nil
	})
	for name, text := range map[string]string{
		"approve": "werbot: approval required a1: https://werbot.test/approvals/a1; rerun after approval",
		"deny":    "werbot: tool call denied: not allowed (opaque)",
	} {
		mcp.AddTool(s, &mcp.Tool{Name: name}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		})
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{JSONResponse: true, DisableLocalhostProtection: true})
	u := &upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			u.gets.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// dial is a gateway stream to the upstream.
func (u *upstream) dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", u.srv.Listener.Addr().String())
}

// proxyBackend is a fakeBackend whose streams reach up.
type proxyBackend struct {
	*fakeBackend
	up *upstream
}

func (b proxyBackend) Dial(ctx context.Context, resource string) (net.Conn, error) {
	b.mu.Lock()
	b.dials = append(b.dials, resource)
	b.mu.Unlock()
	return b.up.dial(ctx)
}

// refusingBackend is a fakeBackend whose gateway refuses every stream with text.
type refusingBackend struct {
	*fakeBackend
	text Refusal
}

func (b refusingBackend) Dial(context.Context, string) (net.Conn, error) {
	return nil, b.text
}
