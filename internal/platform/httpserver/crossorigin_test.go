package httpserver_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

const (
	inviteMember = "/werbot.v1.MemberService/InviteMember"
	uiOrigin     = "https://ui.example.test"
)

var (
	sameOrigin = map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://werbot.example.test"}
	crossSite  = map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://other.example.test"}
)

// crossOriginSend returns a func that sends one request to
// https://werbot.example.test<path> through CrossOrigin(next, trusted...) and
// answers the status and whether next was called.
func crossOriginSend(t *testing.T, trusted ...string) func(method, path string, hdr map[string]string) (int, bool) {
	t.Helper()
	called := false
	h, err := httpserver.CrossOrigin(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }), trusted...)
	require.NoError(t, err)
	return func(method, path string, hdr map[string]string) (int, bool) {
		called = false
		req := httptest.NewRequest(method, "https://werbot.example.test"+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, called
	}
}

// A changing request reaches the handler from the server's own origin, from a
// trusted origin and from a client that is no browser; from any other origin
// it is 403 and the handler is not called. Reads always pass.
func TestCrossOriginProtection(t *testing.T) {
	send := crossOriginSend(t, uiOrigin)
	for _, c := range []struct {
		name, method string
		hdr          map[string]string
		ok           bool
	}{
		{"same origin", "POST", sameOrigin, true},
		{"same origin without Sec-Fetch-Site", "POST", map[string]string{"Origin": "https://werbot.example.test"}, true},
		{"user navigation", "POST", map[string]string{"Sec-Fetch-Site": "none"}, true},
		{"no browser", "POST", nil, true},
		{"trusted origin", "POST", map[string]string{"Origin": uiOrigin}, true},
		{"trusted origin, same site", "POST", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": uiOrigin}, true},
		{"cross-site read", "GET", crossSite, true},
		{"cross-site", "POST", crossSite, false},
		{"cross-site without Origin", "POST", map[string]string{"Sec-Fetch-Site": "cross-site"}, false},
		{"same site, not trusted", "POST", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://other.example.test"}, false},
		{"foreign Origin without Sec-Fetch-Site", "POST", map[string]string{"Origin": "https://other.example.test"}, false},
		{"opaque Origin", "POST", map[string]string{"Origin": "null"}, false},
		{"cross-site DELETE", "DELETE", crossSite, false},
	} {
		code, called := send(c.method, inviteMember, c.hdr)
		assert.Equal(t, c.ok, called, c.name)
		if c.ok {
			assert.Equal(t, http.StatusOK, code, c.name)
		} else {
			assert.Equal(t, http.StatusForbidden, code, c.name)
		}
	}

	_, called := crossOriginSend(t)("POST", inviteMember, map[string]string{"Origin": uiOrigin})
	assert.False(t, called, "without trusted origins the same request is refused")
	_, err := httpserver.CrossOrigin(http.NotFoundHandler(), uiOrigin+"/app")
	assert.ErrorContains(t, err, "invalid origin", "an origin with a path is a mistake of the caller")
}

// webhookPaths has one request path for every pattern of CrossOriginBypass.
var webhookPaths = map[string]string{
	"/api/sso/{kind}/callback":          "/api/sso/saml/callback",
	"POST /saml/{org_id}/sso":           "/saml/0198c0de/sso",
	"/api/ee/scim/v2/":                  "/api/ee/scim/v2/Users",
	"/api/ee/ssf/":                      "/api/ee/ssf/0198c0de",
	"/api/ee/teams/messages":            "/api/ee/teams/messages",
	"/api/ee/telegram/webhook/":         "/api/ee/telegram/webhook/0198c0de",
	"/api/ee/itsm/jira/webhook/":        "/api/ee/itsm/jira/webhook/0198c0de",
	"POST /api/ee/cloud/stripe/webhook": "/api/ee/cloud/stripe/webhook",
}

// The bypass list is exactly these eight patterns, and nothing next to them.
func TestCrossOriginBypassList(t *testing.T) {
	assert.Equal(t, []string{"/api/sso/{kind}/callback", "POST /saml/{org_id}/sso", "/api/ee/scim/v2/", "/api/ee/ssf/", "/api/ee/teams/messages",
		"/api/ee/telegram/webhook/", "/api/ee/itsm/jira/webhook/", "POST /api/ee/cloud/stripe/webhook"}, httpserver.CrossOriginBypass)
	send := crossOriginSend(t)
	for _, pattern := range httpserver.CrossOriginBypass {
		require.Contains(t, webhookPaths, pattern)
		code, called := send("POST", webhookPaths[pattern], crossSite)
		assert.True(t, called, pattern)
		assert.Equal(t, http.StatusOK, code, pattern)
	}
	_, called := send("DELETE", "/saml/0198c0de/sso", crossSite)
	assert.False(t, called, "only the POST of the form")
	_, called = send("PUT", "/api/ee/cloud/stripe/webhook", crossSite)
	assert.False(t, called, "only the POST of Stripe")
	for _, p := range []string{inviteMember, "/werbot.ee.v1.ScimService/CreateToken", "/oauth/token", "/api/sso/saml/callback/x",
		"/saml/0198c0de/metadata", "/saml/0198c0de/sso/x", "/saml/sso", "/api/ee/teams/messages/x", "/api/ee/itsm/callback/jira", "/api/ee/links/callback/slack",
		"/api/ee/cloud/stripe", "/api/ee/cloud/stripe/webhook/x"} {
		_, called := send("POST", p, sameOrigin)
		assert.True(t, called, "same origin "+p)
		code, called := send("POST", p, crossSite)
		assert.False(t, called, p)
		assert.Equal(t, http.StatusForbidden, code, p)
	}
}

// Clients that are no browser send neither Origin nor Sec-Fetch-Site: the
// webhooks, SCIM, the CLI, the agents and the gateways pass on every path.
func TestCrossOriginServerToServer(t *testing.T) {
	send := crossOriginSend(t)
	paths := []string{"/oauth/device_authorization", "/oauth/token", "/werbot.v1.AgentService/StartRun",
		"/werbot.v1.GatewayEnrollService/Enroll", inviteMember}
	for _, p := range webhookPaths {
		paths = append(paths, p)
	}
	for _, p := range paths {
		for _, method := range []string{"POST", "PATCH", "DELETE"} {
			code, called := send(method, p, nil)
			assert.True(t, called, method+" "+p)
			assert.Equal(t, http.StatusOK, code, method+" "+p)
		}
	}
}
