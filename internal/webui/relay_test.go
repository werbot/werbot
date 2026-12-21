package webui_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/webui"
)

// werbot web passes the SSH relay to the API server with the client's token
// and address, and serves the install script of the API server on its exact
// path.
func TestProxyRelayUpgrade(t *testing.T) {
	seen := make(chan http.Header, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ssh/{pool_id}", func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		typ, b, err := c.Read(r.Context())
		if err == nil {
			_ = c.Write(r.Context(), typ, append([]byte(r.PathValue("pool_id")+" "), b...))
		}
		_, _, _ = c.Read(r.Context())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "api") })
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	ui := fstest.MapFS{"index.html": {Data: []byte("<html>app</html>")}}
	web := newWeb(t, webui.Config{APIURL: upstream.URL, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}, ui, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(web.URL, "http")+"/v1/ssh/p1", //nolint:bodyclose // websocket.Dial owns the body
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer abc"}, "X-Forwarded-For": {"203.0.113.7"}}})
	require.NoError(t, err)
	defer func() { _ = c.CloseNow() }()
	require.NoError(t, c.Write(ctx, websocket.MessageBinary, []byte("SSH-2.0-x")))
	typ, b, err := c.Read(ctx)
	require.NoError(t, err)
	assert.Equal(t, websocket.MessageBinary, typ)
	assert.Equal(t, "p1 SSH-2.0-x", string(b))
	hdr := <-seen
	assert.Equal(t, "Bearer abc", hdr.Get("Authorization"))
	assert.Equal(t, []string{"203.0.113.7"}, hdr.Values("X-Forwarded-For"))

	html := map[string]string{"Accept": "text/html"}
	_, _, body := do(t, http.MethodGet, web.URL+"/install.sh", nil, "")
	assert.Equal(t, "api", body)
	for _, p := range []string{"/install.shx", "/install.sh/x", "/v1/", "/v1/sshx"} {
		_, _, body := do(t, http.MethodGet, web.URL+p, html, "")
		assert.Equal(t, "<html>app</html>", body, p)
	}
}
