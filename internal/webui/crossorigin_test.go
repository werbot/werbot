package webui_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/webui"
)

// werbot web refuses a changing request of another origin itself: the API
// server is not called. It trusts no origin but its own. /mcp, which the API
// server checks, and the paths of httpserver.CrossOriginBypass are proxied.
func TestWebCrossOriginProtection(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer upstream.Close()
	web := newWeb(t, webui.Config{APIURL: upstream.URL}, nil, nil)
	const rpc = "/werbot.v1.MemberService/InviteMember"
	cross := map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://other.example.test"}

	for _, c := range []struct {
		name, method, path string
		hdr                map[string]string
		ok                 bool
	}{
		{"same origin", "POST", rpc, map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": web.URL}, true},
		{"same origin without Sec-Fetch-Site", "POST", rpc, map[string]string{"Origin": web.URL}, true},
		{"no browser", "POST", rpc, nil, true},
		{"cross-site read", "GET", "/api/recordings/x.cast", cross, true},
		{"cross-site", "POST", rpc, cross, false},
		{"cross-site module call", "POST", "/werbot.ee.v1.ScimService/CreateToken", cross, false},
		{"cross-site logout", "POST", "/oauth/end_session", cross, false},
		{"foreign Origin without Sec-Fetch-Site", "POST", rpc, map[string]string{"Origin": "https://other.example.test"}, false},
		{"origin of the API server", "POST", rpc, map[string]string{"Origin": upstream.URL}, false},
		{"SAML callback", "POST", "/api/sso/saml/callback", cross, true},
		{"SAML request", "POST", "/saml/00000000-0000-7000-8000-000000000001/sso", cross, true},
		{"another SAML path", "POST", "/saml/00000000-0000-7000-8000-000000000001/metadata", cross, false},
		{"mcp", "POST", "/mcp", cross, true},
	} {
		before := calls.Load()
		code, _, _ := do(t, c.method, web.URL+c.path, c.hdr, "")
		if c.ok {
			assert.Equal(t, http.StatusOK, code, c.name)
			assert.Equal(t, before+1, calls.Load(), c.name+": proxied")
		} else {
			assert.Equal(t, http.StatusForbidden, code, c.name)
			assert.Equal(t, before, calls.Load(), c.name+": the API server must not be called")
		}
	}

	code, _, _ := do(t, "POST", web.URL+"/mcp/", map[string]string{"Sec-Fetch-Site": "cross-site"}, "")
	assert.Equal(t, http.StatusForbidden, code, "only /mcp itself passes")
}
