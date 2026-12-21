package site

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector"
)

func TestSiteTypeL3(t *testing.T) {
	ty, ok := connector.Lookup("site")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryApplications, ty.Category)
	assert.Equal(t, "L3", ty.Level)
	assert.True(t, ty.AgentPrimary)
	action, ok := ty.QueryAction()
	assert.True(t, ok)
	assert.Equal(t, "site.query", action)
	assert.Equal(t, map[string]string{
		"method": "String", "host": "String", "path": "String", "raw_path": "String", "query_keys": "Set<String>",
		"content_type": "String", "content_length": "Long", "is_websocket": "Bool", "grpc_method": "String",
	}, ty.QueryContext)
	assert.Equal(t, []connector.Kind{connector.KindHTTP, connector.KindStream}, ty.Kinds)
	assert.Equal(t, []connector.Kind{connector.KindHTTP, connector.KindStream}, ty.Recorded)
	assert.Equal(t, connector.RecordQuerylog, ty.RecordFormat)
	assert.Equal(t, []connector.CredentialKind{connector.CredentialBasic, connector.CredentialAPIKey,
		connector.CredentialHeaders, connector.CredentialCookie, connector.CredentialClientCert}, ty.Credentials)
	assert.Equal(t, []string{"site.connect", "site.query"}, ty.Actions)
	assert.IsType(t, &sitev1.Config{}, ty.NewConfig())
}

func TestSiteValidate(t *testing.T) {
	ok := func(c *sitev1.Config) { assert.NoError(t, Validate(c), c.String()) }
	bad := func(c *sitev1.Config) { assert.Error(t, Validate(c), c.String()) }
	ok(&sitev1.Config{Upstream: "https://grafana.internal"})
	ok(&sitev1.Config{Upstream: "h2c://grpc:50051"})
	ok(&sitev1.Config{Upstream: "http://x:3000/base", Slug: "grafana", Jwt: true, JwtClaims: []string{"email", "groups"}})
	ok(&sitev1.Config{Upstream: "https://x", TlsSkipVerify: true})
	for _, u := range []string{"ftp://x", "ftp://x:21", "https://u:p@x", "https://x?q=1", "https://x#f", "https://", "",
		"https://x:0", "https://x:70000"} {
		bad(&sitev1.Config{Upstream: u})
	}
	ok(&sitev1.Config{Upstream: "https://x/" + strings.Repeat("a", 2038)}) // exactly 2048 bytes
	bad(&sitev1.Config{Upstream: "https://x/" + strings.Repeat("a", 2039)})
	bad(&sitev1.Config{Upstream: "http://x", CaPem: "x"})
	bad(&sitev1.Config{Upstream: "http://x", TlsSkipVerify: true})
	bad(&sitev1.Config{Upstream: "https://x", CaPem: "not pem"})
	bad(&sitev1.Config{Upstream: "https://x", CaPem: testCAPEM(t), TlsSkipVerify: true})
	ok(&sitev1.Config{Upstream: "https://x", CaPem: testCAPEM(t)})
	for _, s := range []string{"Grafana", "-a", "a-", "a.b", strings.Repeat("a", 64)} {
		bad(&sitev1.Config{Upstream: "https://x", Slug: s})
	}
	bad(&sitev1.Config{Upstream: "https://x", Jwt: true, JwtClaims: []string{"name"}})
	bad(&sitev1.Config{Upstream: "https://x", Jwt: true, JwtClaims: []string{"email", "email"}})
	bad(&sitev1.Config{Upstream: "https://x", JwtClaims: []string{"email"}})
	assert.Error(t, Validate(wrapperspb.String("x")))
}

func TestSiteEndpoint(t *testing.T) {
	ty, _ := connector.Lookup("site")
	for upstream, want := range map[string]uint16{
		"https://grafana.internal": 443, "http://x:3000": 3000, "h2c://x": 80, "http://x": 80,
	} {
		ep := ty.Endpoint(&sitev1.Config{Upstream: upstream})
		require.Len(t, ep.Ports, 1, upstream)
		assert.Equal(t, want, ep.Ports[0].Port, upstream)
	}
	ep := ty.Endpoint(&sitev1.Config{Upstream: "https://grafana.internal"})
	assert.Equal(t, "grafana.internal", ep.Host)
	assert.True(t, ep.Allow("grafana", "grafana", 443))
	assert.False(t, ep.Allow("grafana", "grafana", 8443))
}

func TestUpstreamDefaultPort(t *testing.T) {
	u, err := Upstream(&sitev1.Config{Upstream: "h2c://grpc"})
	require.NoError(t, err)
	assert.Equal(t, "grpc:80", u.Host)
	assert.Equal(t, SchemeH2C, u.Scheme)
	u, err = Upstream(&sitev1.Config{Upstream: "https://[::1]/p"})
	require.NoError(t, err)
	assert.Equal(t, "[::1]:443", u.Host)
	_, err = Upstream(&sitev1.Config{Upstream: "https://u@x"})
	assert.Error(t, err)
}

func TestParseBasic(t *testing.T) {
	b, err := ParseBasic([]byte(`{"username":"u","password":"p"}`))
	require.NoError(t, err)
	assert.Equal(t, Basic{Username: "u", Password: "p"}, b)
	for name, v := range map[string]string{
		"colon":        `{"username":"u:x","password":"p"}`,
		"empty user":   `{"username":"","password":"p"}`,
		"long user":    `{"username":"` + strings.Repeat("u", 257) + `","password":"p"}`,
		"control user": `{"username":"u\u0007","password":"p"}`,
		"not json":     `u:p`,
		"extra field":  `{"username":"u","password":"p","x":1}`,
		"trailing":     `{"username":"u","password":"p"} {}`,
		"newline":      `{"username":"u","password":"a\r\nb"}`,
		"nul":          `{"username":"u","password":"a\u0000b"}`,
		"long pass":    `{"username":"u","password":"` + strings.Repeat("p", 1025) + `"}`,
		"too long":     `{"username":"` + strings.Repeat("u", 256) + `","password":"` + strings.Repeat("p", 1024) + strings.Repeat(" ", 800) + `"}`,
	} {
		_, err := ParseBasic([]byte(v))
		assert.Error(t, err, name)
	}
}

func TestSiteCAPEMLimit(t *testing.T) {
	pem := testCAPEM(t)
	pad := func(n int) string { return pem + strings.Repeat("\n", n-len(pem)) }
	assert.NoError(t, Validate(&sitev1.Config{Upstream: "https://x", CaPem: pad(maxCAPEM)}))
	assert.Error(t, Validate(&sitev1.Config{Upstream: "https://x", CaPem: pad(maxCAPEM + 1)}))
}

func TestParseCookie(t *testing.T) {
	cs, err := ParseCookie([]byte("sid=1; csrf=2"))
	require.NoError(t, err)
	assert.Len(t, cs, 2)
	pairs := func(n int) string {
		p := make([]string, n)
		for i := range p {
			p[i] = fmt.Sprintf("c%d=v", i)
		}
		return strings.Join(p, "; ")
	}
	_, err = ParseCookie([]byte(pairs(32)))
	require.NoError(t, err)
	_, err = ParseCookie([]byte("a=" + strings.Repeat("v", MaxCookieCredential-2)))
	require.NoError(t, err)
	for name, v := range map[string]string{
		"empty": "", "no pair": "x", "33 pairs": pairs(33), "too long": "a=" + strings.Repeat("v", MaxCookieCredential-1),
		"__Host-werbot": "__Host-werbot_app=1", "__Secure-werbot": "x=1; __secure-werbot_x=1", "werbot": "Werbot_s=1",
	} {
		_, err := ParseCookie([]byte(v))
		assert.Error(t, err, name)
	}
}

func TestSubdomain(t *testing.T) {
	got, err := Subdomain(&sitev1.Config{Slug: "grafana"}, "Any_Name")
	require.NoError(t, err)
	assert.Equal(t, "grafana", got)
	got, err = Subdomain(&sitev1.Config{}, "metrics")
	require.NoError(t, err)
	assert.Equal(t, "metrics", got)
	for _, name := range []string{"-a", "a-", "a.b", strings.Repeat("a", 64)} {
		_, err = Subdomain(&sitev1.Config{}, name)
		assert.ErrorContains(t, err, "set slug", name)
	}
}

func TestReservedCookieName(t *testing.T) {
	for _, name := range []string{"__Host-werbot_app", "__host-WERBOT_state", "__Secure-werbot_x", "werbot", "WERBOT_z"} {
		assert.True(t, ReservedCookieName(name), name)
	}
	for _, name := range []string{"theme", "sid", "__Host-app", "my_werbot", ""} {
		assert.False(t, ReservedCookieName(name), name)
	}
}

func TestDefaultPort(t *testing.T) {
	assert.Equal(t, "443", DefaultPort(SchemeHTTPS))
	assert.Equal(t, "80", DefaultPort(SchemeHTTP))
	assert.Equal(t, "80", DefaultPort(SchemeH2C))
	assert.Empty(t, DefaultPort("ftp"))
}
