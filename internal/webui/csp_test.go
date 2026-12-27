package webui_test

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/webui"
)

func TestWebUICSPExtra(t *testing.T) {
	const (
		scripts = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'"
		tail    = "; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'"
		source  = "https://challenges.cloudflare.com"
	)
	web := newWeb(t, webui.Config{APIURL: "http://127.0.0.1:1"}, fstest.MapFS{
		"index.html": {Data: []byte("<html>app</html>")},
		"csp.json":   {Data: []byte(`[{"prefix": "/signup", "script-src": ["` + source + `"], "frame-src": ["` + source + `"]}]`)},
	}, nil)
	for path, want := range map[string]string{
		"/signup":        scripts + " " + source + "; frame-src 'self' " + source + tail,
		"/signup/verify": scripts + " " + source + "; frame-src 'self' " + source + tail,
		"/":              scripts + tail,
		"/login":         scripts + tail,
		"/%73ignup":      scripts + tail,
	} {
		code, hdr, body := do(t, "GET", web.URL+path, map[string]string{"Accept": "text/html"}, "")
		assert.Equal(t, 200, code, path)
		assert.Equal(t, "<html>app</html>", body, path)
		assert.Equal(t, want, hdr.Get("Content-Security-Policy"), path)
	}
}
