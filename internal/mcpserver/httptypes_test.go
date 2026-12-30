package mcpserver

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cloudType registers a type whose path is a URL and that takes a role, for
// the time of a test.
func cloudType(t *testing.T) string {
	t.Helper()
	const typ = "test_cloud"
	RegisterHTTPType(typ, HTTPToolOptions{PathIsURL: true, NeedsRole: true})
	t.Cleanup(func() { delete(httpTypes, typ) })
	return typ
}

func TestRegisterHTTPType(t *testing.T) {
	opt, ok := httpTypes["site"]
	require.True(t, ok)
	assert.Equal(t, HTTPToolOptions{}, opt)
	for _, typ := range []string{"site", "Site", "", "a-b", strings.Repeat("a", 33)} {
		assert.Panics(t, func() { RegisterHTTPType(typ, HTTPToolOptions{}) }, "%q", typ)
	}
}

func TestListResourcesHTTP(t *testing.T) {
	a := siteAPI(t)
	cs, _ := siteServer(t, a, nil)
	got := map[string]*HTTPToolOptions{}
	for _, r := range decode[resourcesOutput](t, callTool(t, cs, "list_resources", map[string]any{})).Resources {
		got[r.Name] = r.HTTPRequest
	}
	assert.Equal(t, map[string]*HTTPToolOptions{"srv": nil, "db": nil, "cloud": {}}, got)
}

// TestHTTPRequestInput: refused input is a tool error and opens no stream.
func TestHTTPRequestInput(t *testing.T) {
	a := siteAPI(t)
	up := newSite(t, func(http.ResponseWriter, *http.Request) {})
	cs, b := siteServer(t, a, up.dial)
	many := func(n int, name string) map[string]any {
		out := map[string]any{}
		for i := range n {
			out[fmt.Sprintf(name, i)] = "v"
		}
		return out
	}
	header := func(name, value string) map[string]any { return map[string]any{"headers": map[string]any{name: value}} }

	for name, args := range map[string]map[string]any{ // the bounds themselves pass
		"path":    {"path": "/" + strings.Repeat("a", 8<<10-1)},
		"query":   {"query": many(64, "k%d")},
		"headers": {"headers": many(32, "X-H%d")},
		"header":  header(strings.Repeat("a", 64), strings.Repeat("v", 4<<10)),
		"body":    {"method": "POST", "body": strings.Repeat("b", MaxRequestBody)},
	} {
		assert.Equal(t, "ok", httpRequest(t, cs, args).Status, name)
	}
	_, before := b.seen()
	require.Len(t, up.seen(), 5)

	big := many(20, "X-H%d")
	for k := range big {
		big[k] = strings.Repeat("v", 4<<10)
	}
	const target = "path is not a valid request target"
	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"no resource":       {map[string]any{"resource": ""}, "resource is required"},
		"unknown resource":  {map[string]any{"resource": "nope"}, "resource nope not found"},
		"other type":        {map[string]any{"resource": "db"}, "resource db does not accept http_request"},
		"no method":         {map[string]any{"method": ""}, "method must be"},
		"lower method":      {map[string]any{"method": "get"}, "method must be"},
		"long method":       {map[string]any{"method": strings.Repeat("A", 17)}, "method must be"},
		"connect":           {map[string]any{"method": "CONNECT"}, "method must be"},
		"no path":           {map[string]any{"path": ""}, "path is required"},
		"relative path":     {map[string]any{"path": "x"}, "path must start with /"},
		"url":               {map[string]any{"path": "https://cloud.example.test/x"}, "path must start with /"},
		"long path":         {map[string]any{"path": "/" + strings.Repeat("a", 8<<10)}, "path exceeds 8 KiB"},
		"fragment":          {map[string]any{"path": "/x#y"}, target},
		"bad escape":        {map[string]any{"path": "/%zz"}, target},
		"control in path":   {map[string]any{"path": "/x\r\ny"}, target},
		"space in query":    {map[string]any{"path": "/x?a=b c"}, target},
		"other byte":        {map[string]any{"path": "/x?a=é"}, target},
		"many query":        {map[string]any{"query": many(65, "k%d")}, "query"},
		"long query":        {map[string]any{"query": map[string]any{"a": strings.Repeat("v", 8<<10)}}, "query"},
		"role":              {map[string]any{"role": "admin"}, "resource type site does not take a role"},
		"all headers":       {map[string]any{"headers": big}, "the path, the query and the headers exceed 64 KiB"},
		"many headers":      {map[string]any{"headers": many(33, "X-H%d")}, "at most 32 headers"},
		"host":              {header("Host", "v"), "is not allowed"},
		"content length":    {header("content-length", "v"), "is not allowed"},
		"connection":        {header("Connection", "v"), "is not allowed"},
		"transfer encoding": {header("Transfer_Encoding", "v"), "is not allowed"},
		"upgrade":           {header("Upgrade", "v"), "is not allowed"},
		"werbot token":      {header("werbot-token", "v"), "is not allowed"},
		"werbot header":     {header("X-Werbot-Role", "v"), "is not allowed"},
		"werbot folded":     {header("X_Werbot_Role", "v"), "is not allowed"},
		"header name":       {header("a b", "v"), "header names must be"},
		"empty header name": {header("", "v"), "header names must be"},
		"long header name":  {header(strings.Repeat("a", 65), "v"), "header names must be"},
		"header value":      {header("X-A", "v\r\nX-B: w"), "the value of header X-A"},
		"long header value": {header("X-A", strings.Repeat("v", 4<<10+1)), "the value of header X-A"},
		"header twice":      {map[string]any{"headers": map[string]any{"X-A": "v", "x-a": "w"}}, "header X-A is set twice"},
		"body":              {map[string]any{"method": "POST", "body": strings.Repeat("b", MaxRequestBody+1)}, "request body exceeds 1 MiB"},
	} {
		msg := errText(t, callTool(t, cs, "http_request", siteArgs(tc.args)))
		assert.Contains(t, msg, tc.want, name)
		assert.Equal(t, "error", lastStatus(t, a), name)
	}
	_, dials := b.seen()
	assert.Len(t, dials, len(before), "refused input opens no stream")
	assert.Len(t, up.seen(), 5)
}

// TestHTTPRequestURLType: a type with PathIsURL takes one https URL and sends
// the path and the host of it; its role goes out as a header.
func TestHTTPRequestURLType(t *testing.T) {
	a := siteAPI(t)
	a.resources[len(a.resources)-1].Type = cloudType(t)
	up := newSite(t, func(http.ResponseWriter, *http.Request) {})
	cs, b := siteServer(t, a, up.dial)

	out := httpRequest(t, cs, map[string]any{"path": "https://api.example.test/v1/x?a=1", "role": "reader"})
	assert.Equal(t, "ok", out.Status)
	require.Len(t, up.seen(), 1)
	got := up.seen()[0]
	assert.Equal(t, []string{"api.example.test", "/v1/x?a=1", "reader"}, []string{got.host, got.target, got.header.Get("X-Werbot-Role")})

	for _, path := range []string{"/v1/x", "http://api.example.test/", "https://u:p@api.example.test/", "https://api.example.test:8443/", "https:///x",
		"https:x", "https://api.example.test/#f"} {
		assert.Contains(t, errText(t, callTool(t, cs, "http_request", siteArgs(map[string]any{"path": path}))), "path must be an absolute https URL", path)
	}
	assert.Contains(t, errText(t, callTool(t, cs, "http_request", siteArgs(map[string]any{"path": "https://api.example.test/", "role": "a\nb"}))), "role")
	_, dials := b.seen()
	assert.Len(t, dials, 1)
}
