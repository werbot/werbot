package mcpconnector

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
)

func TestConnectorLifecycle(t *testing.T) {
	up := mcptest.NewUpstream(t, mcptest.Options{Stateless: true})
	base := runtime.NumGoroutine()
	c := New()
	require.Equal(t, "mcp", c.Type())
	typ, ok := connector.Lookup("mcp")
	require.True(t, ok)
	require.ElementsMatch(t, typ.Kinds, c.Kinds())
	require.LessOrEqual(t, runtime.NumGoroutine(), base, "goroutines before the first Serve")

	h := newHarness(t, up.URL, up.CAPEM)
	user, conn := net.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- c.Serve(ctx, h.session(conn)) }()
	require.Equal(t, 200, postOn(t, user, callBody("echo", `{}`)))
	cancel()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return within 1s of the cancel")
	}
	es := h.rec.Entries()
	require.Len(t, es, 1, "the tools/call reached Recording.Event")
	require.Equal(t, "tool_call", es[0].Kind)
	require.Equal(t, "echo", es[0].Text)
	_ = user.Close()
	for deadline := time.Now().Add(2 * time.Second); runtime.NumGoroutine() > base && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), base, "goroutines left after Serve")

	// a client closing its stream ends Serve without an error
	user, conn = net.Pipe()
	go func() { served <- c.Serve(t.Context(), h.session(conn)) }()
	_ = user.Close()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after the client closed")
	}
}

func TestConnectorSecretNotLogged(t *testing.T) {
	const marker = "mcp-secret-marker-7f3a"
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	var hs []*harness
	for _, sec := range []gateway.Secret{
		{Kind: "headers", Value: []byte(`{"X-Api-Key":"` + marker + `"}`)},
		{Kind: "bearer", Value: []byte(marker)},
		{Kind: "assertion", Value: []byte(marker)},
		{Kind: "headers", Value: []byte(marker)}, // not a JSON object: the session refuses it
	} {
		h, up := upstreamHarness(t, mcptest.Options{})
		hs = append(hs, h)
		h.secret = sec
		h.hooks.RefreshCredential = func(context.Context) (gateway.Secret, error) { return sec, nil }
		up.Fail401(2)
		_, body, _ := h.tryPost(callBody("echo", `{}`), nil)
		up.Down()
		_, body2, _ := h.tryPost(callBody("echo", `{}`), nil)
		if bytes.Contains(body, []byte(marker)) || bytes.Contains(body2, []byte(marker)) {
			t.Fatal("the secret reached the client in an error")
		}
	}
	var errs []error
	require.Eventually(t, func() bool {
		errs = nil
		for _, h := range hs {
			errs = append(errs, h.serveErrors()...)
		}
		return len(errs) > 0
	}, time.Second, 10*time.Millisecond, "the invalid headers credential fails its session")
	for _, err := range errs {
		if strings.Contains(err.Error(), marker) {
			t.Fatal("the secret reached a Serve error")
		}
	}
	if strings.Contains(logs.String(), marker) {
		t.Fatal("the secret reached slog.Default")
	}
}

func TestProxyRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		version   string
		stateless bool
	}{{v2025, false}, {v2026, true}, {v2026, false}} {
		t.Run(tc.version, func(t *testing.T) {
			h, up := upstreamHarness(t, mcptest.Options{Stateless: tc.stateless})
			cs := h.connect(tc.version)
			direct := directSession(t, up, tc.version)
			got, err := cs.ListTools(t.Context(), nil)
			require.NoError(t, err)
			want, err := direct.ListTools(t.Context(), nil)
			require.NoError(t, err)
			require.Equal(t, want.Tools, got.Tools)
			text, isErr := toolText(t, callEcho(t, cs, map[string]any{"q": "x"}))
			require.False(t, isErr)
			require.JSONEq(t, `{"q":"x"}`, text)

			var sessionIDs, methods int
			for _, hit := range up.Hits() {
				if hit.Header.Get("Mcp-Session-Id") != "" {
					sessionIDs++
				}
				if hit.Header.Get("Mcp-Method") == "tools/call" && hit.Header.Get("Mcp-Name") == "echo" {
					methods++
				}
			}
			if tc.stateless {
				require.Zero(t, sessionIDs)
				require.Positive(t, methods, "Mcp-Method and Mcp-Name reach the upstream")
			} else {
				require.Positive(t, sessionIDs, "the upstream's Mcp-Session-Id comes back to it")
			}
		})
	}
}

// directSession is a go-sdk client session straight to up.
func directSession(t *testing.T, up *mcptest.Upstream, version string) *mcp.ClientSession {
	h := newHarness(t, up.URL, up.CAPEM)
	client, err := newClient(h.session(nil).Dial, h.cfg)
	require.NoError(t, err)
	t.Cleanup(client.CloseIdleConnections)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: up.URL, HTTPClient: client, MaxRetries: -1, DisableStandaloneSSE: true},
		&mcp.ClientSessionOptions{ProtocolVersion: version})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestOriginCheck(t *testing.T) {
	for origin, want := range map[string]int{
		"https://evil.example":    403,
		"null":                    403,
		"http://127.0.0.1:10443":  200,
		"http://localhost:10443":  200,
		"http://[::1]:10443":      200,
		"":                        200,
		"http://localhost.evil.x": 403,
	} {
		h, up := upstreamHarness(t, mcptest.Options{Stateless: true})
		status, _ := h.post(callBody("echo", `{}`), map[string]string{"Origin": origin})
		require.Equal(t, want, status, "Origin %q", origin)
		if want == 403 {
			require.Empty(t, up.Hits(), "Origin %q reached the upstream", origin)
		}
	}
}

func TestStrictJSON(t *testing.T) {
	h, up := upstreamHarness(t, mcptest.Options{})
	for name, tc := range map[string]struct {
		body string
		code int
	}{
		"duplicate top-level key": {`{"jsonrpc":"2.0","id":1,"id":2,"method":"tools/call","params":{"name":"echo"}}`, -32602},
		"duplicate argument":      {callBody("echo", `{"a":1,"a":2}`), -32602},
		"duplicate nested":        {callBody("echo", `{"a":[{"b":1,"B":2}]}`), -32602},
		"case-folded name":        {`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","Name":"delete_issue"}}`, -32602},
		"kelvin fold":             {`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"k":1,"K":2}}}`, -32602},
		"not utf-8":               {"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"\xff\"}", -32700},
		"not json":                {`{"jsonrpc":"2.0",`, -32700},
		"batch":                   {`[` + callBody("echo", `{}`) + `]`, -32600},
		"bad version":             {`{"jsonrpc":"1.0","id":1,"method":"ping"}`, -32600},
		"no version":              {`{"id":1,"method":"ping"}`, -32600},
		"unknown member":          {`{"jsonrpc":"2.0","id":1,"method":"ping","Method":"x"}`, -32602},
		"extra member":            {`{"jsonrpc":"2.0","id":1,"method":"ping","x":1}`, -32600},
	} {
		status, body := h.post(tc.body, nil)
		require.Equal(t, 400, status, name)
		require.Equal(t, tc.code, rpcCode(t, body), name)
	}
	status, _ := h.post(callBody("echo", `{}`), map[string]string{"Content-Type": "text/plain"})
	require.Equal(t, 415, status)
	big := callBody("echo", `{"a":"`+strings.Repeat("x", MaxRequestBody)+`"}`)
	status, _ = h.post(big, nil)
	require.Equal(t, 413, status)
	require.Empty(t, up.Hits(), "a refused request reached the upstream")
}

func TestHeaderBodyMismatch(t *testing.T) {
	h, up := upstreamHarness(t, mcptest.Options{Stateless: true})
	for name, hdr := range map[string]map[string]string{
		"name differs":    {"Mcp-Name": "a", "Mcp-Method": "tools/call"},
		"method differs":  {"Mcp-Method": "tools/list", "Mcp-Name": "b"},
		"2026 no name":    {"Mcp-Protocol-Version": v2026, "Mcp-Method": "tools/call"},
		"2026 no method":  {"Mcp-Protocol-Version": v2026, "Mcp-Name": "b"},
		"2025 name wrong": {"Mcp-Protocol-Version": v2025, "Mcp-Name": "a"},
	} {
		status, body := h.post(callBody("b", `{}`), hdr)
		require.Equal(t, 400, status, name)
		require.Equal(t, mcp.CodeHeaderMismatch, rpcCode(t, body), name)
	}
	require.Empty(t, up.Hits(), "a mismatched request reached the upstream")

	status, _ := h.post(callBody("echo", `{}`), map[string]string{"Mcp-Protocol-Version": v2025})
	require.Equal(t, 200, status)
	require.Len(t, up.Hits(), 1)
}

// postOn writes one POST of body on conn and reads its status.
func postOn(t *testing.T, conn net.Conn, body string) int {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	require.NoError(t, req.Write(conn))
	res, err := http.ReadResponse(bufio.NewReader(conn), req)
	require.NoError(t, err)
	_ = res.Body.Close()
	return res.StatusCode
}

// lockedBuffer is a bytes.Buffer safe for concurrent writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
