package mcptest

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options switch the behaviour of an Upstream.
type Options struct {
	JSONResponse bool // answer POSTs with application/json instead of text/event-stream
	Stateless    bool // no Mcp-Session-Id; serves 2026-07-28 requests (a stateful go-sdk server refuses them)
}

// Hit is one request an Upstream received.
type Hit struct {
	Method string
	Header http.Header
	Body   []byte
}

// Upstream is an MCP server (go-sdk, Streamable HTTP at /mcp) with the
// tools get_issue (readOnlyHint), delete_issue, echo (answers its
// arguments) and sample (asks the client for sampling: an input request on
// 2026-07-28, sampling/createMessage before). It keeps a journal of the
// requests it got, can answer 401 or drop connections.
type Upstream struct {
	URL   string // https://127.0.0.1:<port>/mcp; set by NewUpstream
	CAPEM string // the PEM of the server certificate; set by NewUpstream

	server *mcp.Server
	mu     sync.Mutex
	hits   []Hit
	down   bool
	fail   int // the next fail requests answer 401
}

// NewHandler is an Upstream and its HTTP handler, without a listener.
func NewHandler(opts Options) (*Upstream, http.Handler) {
	u := &Upstream{server: mcp.NewServer(&mcp.Implementation{Name: "mcptest", Version: "1"}, nil)}
	schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer"}}}`)
	u.server.AddTool(&mcp.Tool{Name: "get_issue", Description: "Get an issue", InputSchema: schema,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, text("issue"))
	u.server.AddTool(&mcp.Tool{Name: "delete_issue", Description: "Delete an issue", InputSchema: schema}, text("deleted"))
	u.SetTool(&mcp.Tool{Name: "echo", Description: "Echo the arguments", InputSchema: json.RawMessage(`{"type":"object"}`)})
	u.server.AddTool(&mcp.Tool{Name: "sample", Description: "Ask the client for sampling",
		InputSchema: json.RawMessage(`{"type":"object"}`)}, sample)
	sdk := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return u.server },
		&mcp.StreamableHTTPOptions{JSONResponse: opts.JSONResponse, Stateless: opts.Stateless,
			// stand gateways reach it at host.docker.internal, which Docker Desktop and OrbStack deliver over loopback
			DisableLocalhostProtection: true})
	mux := http.NewServeMux()
	mux.Handle("/mcp", sdk)
	return u, u.record(mux)
}

// NewUpstream serves NewHandler on 127.0.0.1 over TLS until t ends.
func NewUpstream(t *testing.T, opts Options) *Upstream {
	u, h := NewHandler(opts)
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	u.URL = srv.URL + "/mcp"
	u.CAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	return u
}

// SetTool adds t, or replaces the tool of its name, answering its arguments.
func (u *Upstream) SetTool(t *mcp.Tool) {
	u.Handle(t, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return text(string(req.Params.Arguments))(ctx, req)
	})
}

// Handle adds t, or replaces the tool of its name, answering with h.
func (u *Upstream) Handle(t *mcp.Tool, h mcp.ToolHandler) { u.server.AddTool(t, h) }

// Down drops every request without an answer until Up.
func (u *Upstream) Down() { u.set(func() { u.down = true }) }

// Up answers requests again.
func (u *Upstream) Up() { u.set(func() { u.down = false }) }

// Fail401 answers the next n requests with 401.
func (u *Upstream) Fail401(n int) { u.set(func() { u.fail = n }) }

// Hits are the requests received so far, dropped and refused ones included.
func (u *Upstream) Hits() []Hit {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]Hit(nil), u.hits...)
}

func (u *Upstream) set(f func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	f()
}

// record journals each request, then drops it (Down), refuses it (Fail401)
// or serves it.
func (u *Upstream) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		u.mu.Lock()
		u.hits = append(u.hits, Hit{Method: r.Method, Header: r.Header.Clone(), Body: body})
		down, fail := u.down, u.fail > 0
		if fail {
			u.fail--
		}
		u.mu.Unlock()
		switch {
		case down:
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
		case fail:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// text is a tool answering s.
func text(s string) mcp.ToolHandler {
	return func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}, nil
	}
}

// sample asks the client for one sampling and answers "sampled" once it has
// the answer. The go-sdk sends the input request as sampling/createMessage
// to a client before 2026-07-28.
func sample(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if len(req.Params.InputResponses) > 0 {
		return text("sampled")(ctx, req)
	}
	msg := []*mcp.SamplingMessage{{Role: "user", Content: &mcp.TextContent{Text: "hi"}}} //nolint:staticcheck // the gateway must block deprecated sampling too
	return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{
		"s": &mcp.CreateMessageParams{MaxTokens: 16, Messages: msg}, //nolint:staticcheck // as above
	}}, nil
}
