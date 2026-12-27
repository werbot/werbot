package httpserver_test

import (
	"crypto/sha256"
	"encoding/base64"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

const cspTail = "; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'"

// cspIndex is a UI with one inline script and, unless extra is empty, a csp.json;
// scripts is the script-src directive of its base policy.
func cspIndex(extra string) (ui fstest.MapFS, scripts string) {
	ui = fstest.MapFS{"index.html": {Data: []byte("<script>start()</script>")}, "_app/a.js": {Data: []byte("js")}}
	if extra != "" {
		ui["csp.json"] = &fstest.MapFile{Data: []byte(extra)}
	}
	sum := sha256.Sum256([]byte("start()"))
	return ui, "default-src 'self'; script-src 'self' 'wasm-unsafe-eval' 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

func policyOf(h http.Handler, target string) string {
	return getAccept(h, target, "text/html").Header().Get("Content-Security-Policy")
}

func TestSPACSPExtra(t *testing.T) {
	ui, scripts := cspIndex(`[{"prefix": "/signup", "script-src": ["https://challenges.cloudflare.com"], "frame-src": ["https://challenges.cloudflare.com"]}]`)
	h := httpserver.SPA(ui)
	extended := scripts + " https://challenges.cloudflare.com; frame-src 'self' https://challenges.cloudflare.com" + cspTail
	for _, p := range []string{"/signup", "/signup/", "/signup/verify", "/signup?next=/login", "/signup/a%20b"} {
		assert.Equal(t, extended, policyOf(h, p), p)
	}
	for _, p := range []string{
		"/", "/login", "/_app/a.js", "/signupx", "/signup-x", "/x/signup", "/login?next=/signup",
		"/SIGNUP", "/Signup/verify", // upper case
		"/%73ignup", "/%73ignup/verify", "/signup%2Fverify", "/%2Fsignup", "/%73ignup/é", // encoded
		"//signup", "//signup/verify", "/./signup", // not canonical
		"/signup/../login", "/signup/..", "/signup/%2e%2e/login", "/signup/..%2Flogin", "/signup/a%2F..%2F..%2Flogin", // leave the prefix
	} {
		assert.Equal(t, scripts+cspTail, policyOf(h, p), p)
	}
}

// Every path keeps the policy of a UI without csp.json when the file is absent or lists nothing.
func TestSPACSPExtraNone(t *testing.T) {
	for _, extra := range []string{"", "[]", `[{"prefix": "/signup"}]`} {
		ui, scripts := cspIndex(extra)
		h := httpserver.SPA(ui)
		for _, p := range []string{"/", "/signup", "/signup/verify"} {
			assert.Equal(t, scripts+cspTail, policyOf(h, p), "%q %s", extra, p)
		}
	}
}

// A directive without sources is not written, and an entry reaches no other prefix.
func TestSPACSPExtraDirectives(t *testing.T) {
	ui, scripts := cspIndex(`[
		{"prefix": "/a", "script-src": ["https://one.example.test:8443", "https://two.example.test"]},
		{"prefix": "/b", "frame-src": ["https://one.example.test", "https://two.example.test"]},
		{"prefix": "/a/c", "frame-src": ["https://three.example.test"]}]`)
	h := httpserver.SPA(ui)
	scriptsOnly := scripts + " https://one.example.test:8443 https://two.example.test" + cspTail
	assert.Equal(t, scriptsOnly, policyOf(h, "/a"))
	assert.Equal(t, scripts+"; frame-src 'self' https://one.example.test https://two.example.test"+cspTail, policyOf(h, "/b"))
	assert.Equal(t, scriptsOnly, policyOf(h, "/a/c"), "the first entry that matches wins")
}

// The prefix "/" is the start page alone, not the whole UI.
func TestSPACSPExtraRoot(t *testing.T) {
	ui, scripts := cspIndex(`[{"prefix": "/", "frame-src": ["https://x.example.test"]}]`)
	h := httpserver.SPA(ui)
	assert.Equal(t, scripts+"; frame-src 'self' https://x.example.test"+cspTail, policyOf(h, "/"))
	for _, p := range []string{"/login", "//login", "/signup/verify"} {
		assert.Equal(t, scripts+cspTail, policyOf(h, p), p)
	}
}

// spaPanic returns the value SPA(ui) panics with, nil when it does not.
func spaPanic(ui fs.FS) (v any) {
	defer func() { v = recover() }()
	httpserver.SPA(ui)
	return nil
}

func TestSPACSPExtraInvalid(t *testing.T) {
	source := func(s string) string { return `[{"prefix": "/signup", "script-src": ["` + s + `"]}]` }
	entries := func(n int) string {
		return "[" + strings.TrimSuffix(strings.Repeat(`{"prefix": "/signup"},`, n), ",") + "]"
	}
	sources := func(directive string, n int) string {
		return `[{"prefix": "/signup", "` + directive + `": [` + strings.TrimSuffix(strings.Repeat(`"https://x.example.test",`, n), ",") + `]}]`
	}
	for _, valid := range []string{source("https://x.example.test"), entries(8), sources("script-src", 4), sources("frame-src", 4)} {
		ui, _ := cspIndex(valid)
		assert.Nil(t, spaPanic(ui), valid)
	}

	invalid := map[string]string{
		"http source":         source("http://x"),
		"wildcard":            source("https://*.x"),
		"keyword":             source("'unsafe-inline'"),
		"path":                source("https://x/path"),
		"scheme only":         source("https:"),
		"empty source":        source(""),
		"upper-case source":   source("https://X"),
		"user info":           source("https://a@x"),
		"second source":       source("https://x https://y"),
		"second directive":    source("https://x; script-src *"),
		"source with newline": source(`https://x\n`),
		"long port":           source("https://x:123456"),
		"frame source":        `[{"prefix": "/signup", "frame-src": ["https://ok.example.test", "*"]}]`,
		"no slash":            `[{"prefix": "signup"}]`,
		"no leading slash":    `[{"prefix": "x/signup"}]`,
		"no prefix":           `[{"script-src": ["https://x"]}]`,
		"upper-case prefix":   `[{"prefix": "/Signup"}]`,
		"encoded prefix":      `[{"prefix": "/%73ignup"}]`,
		"dots in prefix":      `[{"prefix": "/signup/.."}]`,
		"newline in prefix":   `[{"prefix": "/signup\n"}]`,
		"null entry":          `[null]`,
		"later entry":         `[{"prefix": "/signup"}, {"prefix": "x"}]`,
		"9 entries":           entries(9),
		"5 script sources":    sources("script-src", 5),
		"5 frame sources":     sources("frame-src", 5),
		"unknown directive":   `[{"prefix": "/signup", "connect-src": ["https://x"]}]`,
		"repeated member":     `[{"prefix": "/signup", "prefix": "/"}]`,
		"not a list":          `{"prefix": "/signup"}`,
		"not JSON":            `prefix: /signup`,
		"data after the list": `[] []`,
		"empty file":          " ",
	}
	for name, extra := range invalid {
		t.Run(name, func(t *testing.T) {
			ui, _ := cspIndex(extra)
			requireInvalidCSP(t, spaPanic(ui))
		})
	}

	t.Run("unreadable", func(t *testing.T) {
		requireInvalidCSP(t, spaPanic(fstest.MapFS{"csp.json": {Mode: fs.ModeDir}}))
	})
}

func requireInvalidCSP(t *testing.T, v any) {
	t.Helper()
	msg, ok := v.(string)
	require.True(t, ok, "SPA panicked with %v", v)
	reason, ok := strings.CutPrefix(msg, "httpserver: invalid csp.json: ")
	require.True(t, ok, msg)
	require.NotEmpty(t, reason)
}

// The policy stays the same for every answer below the prefix: a page, a file and a 404.
func TestSPACSPExtraMethods(t *testing.T) {
	ui, scripts := cspIndex(`[{"prefix": "/signup", "frame-src": ["https://x.example.test"]}]`)
	ui["signup/a.js"] = &fstest.MapFile{Data: []byte("js")}
	h := httpserver.SPA(ui)
	for _, c := range []struct {
		method, path, accept string
		code                 int
	}{
		{"HEAD", "/signup", "text/html", 200},
		{"GET", "/signup/a.js", "", 200},
		{"POST", "/signup", "text/html", 404},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("Accept", c.accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, c.code, rec.Code, "%s %s", c.method, c.path)
		assert.Equal(t, scripts+"; frame-src 'self' https://x.example.test"+cspTail, rec.Header().Get("Content-Security-Policy"), "%s %s", c.method, c.path)
	}
}
