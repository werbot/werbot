package mcpconnector

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// Protocol versions the tests speak.
const (
	v2025 = "2025-11-25"
	v2026 = "2026-07-28"
)

// endpoint is what a client of `werbot connect` dials: the local port.
const endpoint = "http://127.0.0.1:10443/mcp"

// harness serves mcp sessions of one resource: every connection a client
// dials is a new session on a net.Pipe, served by Serve until the test ends.
type harness struct {
	t      testing.TB
	cfg    *mcpv1.Config
	secret gateway.Secret
	hooks  gateway.SessionHooks
	agent  bool                        // sessions of an agent run
	rec    *connectortest.MemRecording // the querylog of every session
	reg    *metrics.Registry           // the metrics of every session
	dials  atomic.Int32
	ctx    context.Context
	wg     sync.WaitGroup
	mu     sync.Mutex
	errs   []error // non-nil Serve errors
}

func newHarness(t testing.TB, url, caPEM string) *harness {
	ctx, cancel := context.WithCancel(t.Context())
	h := &harness{t: t, cfg: &mcpv1.Config{Url: url, CaPem: caPEM}, ctx: ctx, rec: &connectortest.MemRecording{}, reg: metrics.NewRegistry()}
	t.Cleanup(func() { cancel(); h.wg.Wait() })
	return h
}

func upstreamHarness(t *testing.T, opts mcptest.Options) (*harness, *mcptest.Upstream) {
	up := mcptest.NewUpstream(t, opts)
	return newHarness(t, up.URL, up.CAPEM), up
}

func (h *harness) session(stream net.Conn) *gateway.Session {
	raw, err := protojson.Marshal(h.cfg)
	require.NoError(h.t, err)
	user := gateway.User{ID: uuid.New(), Login: "alice"}
	if h.agent {
		user.Agent = &gateway.Agent{ID: uuid.New(), RunID: uuid.New()}
	}
	return &gateway.Session{
		ID: uuid.New(), Kind: gateway.KindStream, Front: "test", User: user,
		Resource: gateway.Resource{ID: uuid.New(), Name: "issues", Type: "mcp", Config: raw},
		Secret:   h.secret, Stream: struct{ io.ReadWriteCloser }{stream}, Target: "127.0.0.1:10443", Recording: h.rec, Metrics: h.reg,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			h.dials.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, network, address)
		},
	}
}

// open serves one session and returns the client's end of its stream.
func (h *harness) open() net.Conn {
	client, server := net.Pipe()
	s := h.session(server)
	h.wg.Go(func() {
		if err := New().Serve(gateway.WithHooks(h.ctx, h.hooks), s); err != nil {
			h.mu.Lock()
			h.errs = append(h.errs, err)
			h.mu.Unlock()
		}
	})
	return client
}

// client is an HTTP client whose every connection is a new session.
func (h *harness) client() *http.Client {
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return h.open(), nil }}
	h.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

// connect is a go-sdk client session through the gateway.
func (h *harness) connect(version string) *mcp.ClientSession { return h.connectWith(version, nil) }

// connectWith is connect with the client options opts.
func (h *harness) connectWith(version string, opts *mcp.ClientOptions) *mcp.ClientSession {
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, opts).Connect(h.ctx,
		&mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: h.client(), MaxRetries: -1, DisableStandaloneSSE: true},
		&mcp.ClientSessionOptions{ProtocolVersion: version})
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// post sends body to the gateway with the MCP headers plus hdr (an empty
// value deletes a header) and returns the status and body.
func (h *harness) post(body string, hdr map[string]string) (int, []byte) {
	status, out, err := h.tryPost(body, hdr)
	require.NoError(h.t, err)
	return status, out
}

// tryPost is post that returns the transport error.
func (h *harness) tryPost(body string, hdr map[string]string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, v)
	}
	res, err := h.client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	return res.StatusCode, out, err
}

// serveErrors are the Serve errors so far.
func (h *harness) serveErrors() []error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]error(nil), h.errs...)
}

// rpcCode is the error code of a JSON-RPC answer (0: none).
func rpcCode(t *testing.T, body []byte) int {
	var m struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &m), "%s", body)
	return m.Error.Code
}

// toolText is the text of the first content of a tool result, and isError.
func toolText(t *testing.T, res *mcp.CallToolResult) (string, bool) {
	require.NotEmpty(t, res.Content)
	tc, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok, "content %T", res.Content[0])
	return tc.Text, res.IsError
}

// callEcho calls echo with args on cs.
func callEcho(t *testing.T, cs *mcp.ClientSession, args any) *mcp.CallToolResult {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: args})
	require.NoError(t, err)
	return res
}

// callBody is a raw tools/call request.
func callBody(tool, args string) string {
	return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
}
