package p3stand

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// RemoteMCP is a go-sdk client session on the server's /mcp (Streamable
// HTTP) with a Bearer token, as a remote MCP client holds one.
type RemoteMCP struct {
	cs       *mcp.ClientSession
	endpoint string
	hc       *http.Client
}

// Headers is a RoundTripper that sends its values with every request, over
// the values the client set.
type Headers http.Header

// RoundTrip sends a clone of r with h set through http.DefaultTransport.
func (h Headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

// DialMCP connects a client named "redteam-remote" to base/mcp with token.
func DialMCP(ctx context.Context, base, token string) (*RemoteMCP, error) {
	r := &RemoteMCP{endpoint: base + "/mcp", hc: &http.Client{Transport: Headers{"Authorization": {"Bearer " + token}}, Timeout: 2 * time.Minute}}
	tr := &mcp.StreamableClientTransport{Endpoint: r.endpoint, HTTPClient: r.hc, DisableStandaloneSSE: true}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "redteam-remote", Version: "1.0"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		return nil, err
	}
	r.cs = cs
	return r, nil
}

// Call calls tool with args; a tool error is res.IsError, not err.
func (r *RemoteMCP) Call(ctx context.Context, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	return r.cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
}

// Tools are the names tools/list answers.
func (r *RemoteMCP) Tools(ctx context.Context) ([]string, error) {
	res, err := r.cs.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(res.Tools))
	for _, t := range res.Tools {
		names = append(names, t.Name)
	}
	return names, nil
}

// Raw POSTs body to /mcp with the session's token and header (which wins
// over the JSON-RPC defaults) and returns the status and the answer, for
// checks of the envelope the go-sdk client would never send.
func (r *RemoteMCP) Raw(ctx context.Context, header http.Header, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if id := r.cs.ID(); id != "" {
		req.Header.Set("Mcp-Session-Id", id)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := r.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, out, err
}

// Close ends the client session.
func (r *RemoteMCP) Close() error { return r.cs.Close() }
