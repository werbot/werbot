package webui_test

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/webui"
)

// werbot web proxies exactly /mcp to the server with its body,
// Authorization and Origin (the server checks it); an event stream reaches the client chunk by chunk.
// /mcpx and /mcp/ stay UI routes.
func TestProxyMCP(t *testing.T) {
	var (
		mu         sync.Mutex
		path, auth string
		origin     string
		body       []byte
	)
	next := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		path, auth, origin = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Origin")
		body, _ = io.ReadAll(r.Body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-next // the client has read the first event
		_, _ = io.WriteString(w, "data: two\n\n")
	}))
	defer upstream.Close()
	ui := fstest.MapFS{"index.html": {Data: []byte("<html>app</html>")}}
	web := newWeb(t, webui.Config{APIURL: upstream.URL}, ui, nil)

	req, err := http.NewRequest(http.MethodPost, web.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0"}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer abc")
	req.Header.Set("Origin", "https://web.example.com")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	rd := bufio.NewReader(res.Body)
	line, err := rd.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "data: one\n", line, "the first event arrives before the second is written")
	close(next)
	rest, err := io.ReadAll(rd)
	require.NoError(t, err)
	assert.Equal(t, "\ndata: two\n\n", string(rest))
	mu.Lock()
	assert.Equal(t, "/mcp", path)
	assert.Equal(t, "Bearer abc", auth)
	assert.Equal(t, "https://web.example.com", origin)
	assert.JSONEq(t, `{"jsonrpc":"2.0"}`, string(body))
	mu.Unlock()

	for _, p := range []string{"/mcpx", "/mcp/"} {
		code, _, got := do(t, http.MethodGet, web.URL+p, map[string]string{"Accept": "text/html"}, "")
		assert.Equal(t, http.StatusOK, code, p)
		assert.Equal(t, "<html>app</html>", got, p)
	}
}
