package mcp

import (
	"encoding/pem"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

func TestMCPTypeRegistered(t *testing.T) {
	ty, ok := connector.Lookup("mcp")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryApplications, ty.Category)
	assert.Equal(t, "L3", ty.Level)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Kinds)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Recorded)
	assert.Equal(t, connector.RecordQuerylog, ty.RecordFormat)
	assert.Equal(t, []connector.CredentialKind{connector.CredentialHeaders, connector.CredentialOAuthClientSecret}, ty.Credentials)
	assert.Equal(t, []string{"mcp.connect", "mcp.call"}, ty.Actions)
	assert.IsType(t, &mcpv1.Config{}, ty.NewConfig())
	call, ok := ty.CallAction()
	assert.True(t, ok)
	assert.Equal(t, "mcp.call", call)
}

// testCA is the PEM certificate of a local TLS test server.
func testCA(t *testing.T) string {
	t.Helper()
	srv := httptest.NewTLSServer(nil)
	t.Cleanup(srv.Close)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

func TestMCPValidate(t *testing.T) {
	ok := func() *mcpv1.Config { return &mcpv1.Config{Url: "https://mcp.example.com/mcp"} }
	c := ok()
	require.NoError(t, Validate(c))
	assert.Equal(t, AuthNone, c.GetAuthMode(), `"" becomes none`)
	assert.Empty(t, c.GetAssertionAudience())

	a := &mcpv1.Config{Url: "https://mcp.example.com/mcp", AuthMode: AuthAssertion}
	require.NoError(t, Validate(a))
	assert.Empty(t, a.GetAssertionAudience(), "the default is not stored")
	assert.Equal(t, a.GetUrl(), Audience(a), `"" means the url`)
	a.Url = "https://mcp2.example.com/mcp"
	require.NoError(t, Validate(a))
	assert.Equal(t, "https://mcp2.example.com/mcp", Audience(a), "the default follows a url change")
	a.AssertionAudience = "urn:jira"
	require.NoError(t, Validate(a))
	assert.Equal(t, "urn:jira", Audience(a))

	full := &mcpv1.Config{Url: "https://[::1]:8443/mcp?x=1", AuthMode: AuthOAuth, OauthClientId: "werbot",
		OauthScopes: []string{"read:jira-work", "offline_access"}, TrustAnnotations: true, CaPem: testCA(t),
		ToolClasses: []*mcpv1.ToolClassRule{{Pattern: "delete_*", Classes: []string{"destructive", "write"}}}}
	require.NoError(t, Validate(full))
	require.NoError(t, Validate(&mcpv1.Config{Url: "https://x/mcp", ToolClasses: []*mcpv1.ToolClassRule{{Pattern: "*", Classes: allClasses()}}}),
		"all eight classes")
	require.NoError(t, Validate(&mcpv1.Config{Url: "https://x/mcp", AuthMode: AuthHeaders}))

	for _, u := range []string{"http://x/mcp", "https://u:p@x/mcp", "https://x/mcp#f", "https://x/mcp#", "", "https:///mcp",
		"https://x:0/mcp", "https://x:65536/mcp", "ftp://x", "https://a b/", "https://x/" + strings.Repeat("a", 2048)} {
		assert.ErrorContains(t, Validate(&mcpv1.Config{Url: u}), "url must be an https URL", u)
	}
	rules := make([]*mcpv1.ToolClassRule, 101)
	for i := range rules {
		rules[i] = &mcpv1.ToolClassRule{Pattern: "*", Classes: []string{"read"}}
	}
	for name, mut := range map[string]func(*mcpv1.Config){
		"auth mode":                  func(c *mcpv1.Config) { c.AuthMode = "basic" },
		"client id without oauth":    func(c *mcpv1.Config) { c.AuthMode, c.OauthClientId = AuthHeaders, "werbot" },
		"scopes without oauth":       func(c *mcpv1.Config) { c.OauthScopes = []string{"read"} },
		"long client id":             func(c *mcpv1.Config) { c.AuthMode, c.OauthClientId = AuthOAuth, strings.Repeat("c", 256) },
		"33 scopes":                  func(c *mcpv1.Config) { c.AuthMode, c.OauthScopes = AuthOAuth, slices.Repeat([]string{"s"}, 33) },
		"scope with a space":         func(c *mcpv1.Config) { c.AuthMode, c.OauthScopes = AuthOAuth, []string{"a b"} },
		"scope with a quote":         func(c *mcpv1.Config) { c.AuthMode, c.OauthScopes = AuthOAuth, []string{`a"b`} },
		"empty scope":                func(c *mcpv1.Config) { c.AuthMode, c.OauthScopes = AuthOAuth, []string{""} },
		"audience without assertion": func(c *mcpv1.Config) { c.AssertionAudience = "urn:x" },
		"long audience":              func(c *mcpv1.Config) { c.AuthMode, c.AssertionAudience = AuthAssertion, strings.Repeat("a", 2049) },
		"bad pattern": func(c *mcpv1.Config) {
			c.ToolClasses = []*mcpv1.ToolClassRule{{Pattern: "[", Classes: []string{"read"}}}
		},
		"empty pattern": func(c *mcpv1.Config) { c.ToolClasses = []*mcpv1.ToolClassRule{{Classes: []string{"read"}}} },
		"long pattern": func(c *mcpv1.Config) {
			c.ToolClasses = []*mcpv1.ToolClassRule{{Pattern: strings.Repeat("a", 129), Classes: []string{"read"}}}
		},
		"bogus class": func(c *mcpv1.Config) {
			c.ToolClasses = []*mcpv1.ToolClassRule{{Pattern: "*", Classes: []string{"bogus"}}}
		},
		"no class": func(c *mcpv1.Config) { c.ToolClasses = []*mcpv1.ToolClassRule{{Pattern: "*"}} },
		"9 classes": func(c *mcpv1.Config) {
			c.ToolClasses = []*mcpv1.ToolClassRule{{Pattern: "*", Classes: append(allClasses(), "read")}}
		},
		"101 rules":   func(c *mcpv1.Config) { c.ToolClasses = rules },
		"junk ca_pem": func(c *mcpv1.Config) { c.CaPem = "junk" },
		"long ca_pem": func(c *mcpv1.Config) { c.CaPem = testCA(t) + strings.Repeat("\n", 16384) },
	} {
		c := ok()
		mut(c)
		assert.Error(t, Validate(c), name)
	}
	assert.Error(t, Validate(&wrapperspb.StringValue{}), "another config type")
}

func allClasses() []string {
	var out []string
	for _, c := range shellclass.Classes() {
		out = append(out, string(c))
	}
	return out
}

func TestMCPEndpoint(t *testing.T) {
	ty, _ := connector.Lookup("mcp")
	e, ok, err := ty.EndpointOf([]byte(`{"url":"https://mcp.example.com/mcp"}`))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, connector.Endpoint{Host: "mcp.example.com", Ports: []connector.PortRange{{Port: 443}}}, e)
	assert.True(t, e.Allow("jira", "jira", 443))
	assert.True(t, e.Allow("jira", "mcp.example.com", 443))
	assert.False(t, e.Allow("jira", "jira", 80))

	e, _, err = ty.EndpointOf([]byte(`{"url":"https://mcp.example.com:8443/mcp"}`))
	require.NoError(t, err)
	assert.Equal(t, []connector.PortRange{{Port: 8443}}, e.Ports)
	e, _, err = ty.EndpointOf([]byte(`{"url":"https://[::1]:9443/mcp"}`))
	require.NoError(t, err)
	assert.Equal(t, connector.Endpoint{Host: "::1", Ports: []connector.PortRange{{Port: 9443}}}, e)
	_, _, err = ty.EndpointOf([]byte(`{"url":"http://mcp.example.com/mcp"}`))
	assert.ErrorContains(t, err, "url must be an https URL")
}

func TestToolClasses(t *testing.T) {
	cfg := &mcpv1.Config{ToolClasses: []*mcpv1.ToolClassRule{
		{Pattern: "delete_*", Classes: []string{"destructive"}},
		{Pattern: "get_*", Classes: []string{"read"}},
		{Pattern: "*", Classes: []string{"write", "egress", "write"}},
	}}
	assert.Equal(t, []string{"destructive"}, Classes(cfg, "delete_issue", true), "the first match wins over the hint")
	assert.Equal(t, []string{"read"}, Classes(cfg, "get_issue", false))
	assert.Equal(t, []string{"egress", "write"}, Classes(cfg, "list", false), "ascending, unique")
	assert.Equal(t, []string{"egress", "write"}, cfg.GetToolClasses()[2].GetClasses()[1:], "the config keeps its order")

	assert.Equal(t, []string{"read"}, Classes(&mcpv1.Config{TrustAnnotations: true}, "list", true))
	assert.Equal(t, []string{"opaque"}, Classes(&mcpv1.Config{}, "list", true), "an untrusted hint")
	assert.Equal(t, []string{"opaque"}, Classes(&mcpv1.Config{TrustAnnotations: true}, "list", false))
	assert.Equal(t, []string{"opaque"}, Classes(nil, "list", true))
}

func TestToolVisible(t *testing.T) {
	assert.True(t, ToolVisible(true, nil, nil))
	assert.True(t, ToolVisible(false, []string{"approval"}, nil))
	assert.True(t, ToolVisible(false, nil, []string{"error:custom:x:0"}), "the denial may depend on the arguments")
	assert.False(t, ToolVisible(false, nil, []string{"command:1"}))
	assert.False(t, ToolVisible(false, []string{"mfa"}, nil))
	assert.False(t, ToolVisible(false, nil, []string{"error:compile"}), "a policy that does not compile hides everything")
	assert.False(t, ToolVisible(false, nil, []string{"error:"}))
}

func TestValidToolName(t *testing.T) {
	for _, ok := range []string{"get_issue", "a.b-C_9", strings.Repeat("a", 128)} {
		assert.True(t, ValidToolName(ok), ok)
	}
	for _, bad := range []string{"", "a b", "a/b", "ä", "a\x00", strings.Repeat("a", 129)} {
		assert.False(t, ValidToolName(bad), bad)
	}
}

func TestProxyToolName(t *testing.T) {
	n, ok := ProxyToolName("jira", "get_issue")
	assert.True(t, ok)
	assert.Equal(t, "jira__get_issue", n)
	n, ok = ProxyToolName("jira", "x__y.v-2")
	assert.True(t, ok)
	assert.Equal(t, "jira__x__y.v-2", n)
	for _, tool := range []string{"a b", "", "a/b", "ä", strings.Repeat("a", 129)} {
		n, ok := ProxyToolName("jira", tool)
		assert.False(t, ok, tool)
		assert.Empty(t, n, tool)
	}
	_, ok = ProxyToolName("jira", strings.Repeat("a", 122))
	assert.True(t, ok, "128 characters")
	_, ok = ProxyToolName("jira", strings.Repeat("a", 123))
	assert.False(t, ok, "129 characters")
}
