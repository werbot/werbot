package app

import (
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/webui"
)

// notProxied are the routes of the server that werbot web answers itself, and why.
var notProxied = map[string]string{
	"/":        "web serves the UI",
	"/healthz": "web tells of itself",
	"/readyz":  "web tells of itself, also while the server is down",
}

// TestWebProxiesServerPaths: werbot web passes every public path of the server on to it.
// supportPaths has them all: TestSupportDecidesEveryPath holds it against what the sources
// mount. A new route enters it, and is then red here until web knows it or notProxied names it.
func TestWebProxiesServerPaths(t *testing.T) {
	routes := slices.Sorted(maps.Keys(supportPaths))
	// Not in supportPaths: the Connect services, the paths that Host.Handle leaves to modules, and /mcp.
	routes = append(routes, "/"+werbotv1connect.AuthServiceName+"/", "/werbot.ee.v1.X/", "/api/ee/x/", mcpPath)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "server") }))
	defer server.Close()
	h, err := webui.Handler(webui.Config{APIURL: server.URL}, fstest.MapFS{"index.html": {Data: []byte("web")}},
		&atomic.Bool{}, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	web := httptest.NewServer(h)
	defer web.Close()

	for _, route := range routes {
		_, body := get(t, web.URL+examplePath(route))
		if why, own := notProxied[route]; own {
			assert.NotEqual(t, "server", body, "%s: %s", route, why)
		} else {
			assert.Equal(t, "server", body, "%s: add it to internal/webui, or to notProxied with the reason", route)
		}
	}
	for route := range notProxied {
		assert.Contains(t, routes, route, "the server has no such route any more")
	}
}

var patternVar = regexp.MustCompile(`\{[^}]*\}`)

// examplePath is a path that the http.ServeMux pattern route matches.
func examplePath(route string) string {
	_, path, _ := strings.Cut(route, "/") // without the method
	path = "/" + patternVar.ReplaceAllString(path, "x")
	if path != "/" && strings.HasSuffix(path, "/") {
		path += "x"
	}
	return path
}
