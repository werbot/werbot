package presets

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every preset of the mode "oidc" has what its OIDC client starts with: the
// path of the redirect URI, PKCE on, the role in the groups claim and a hint
// that names the settings of the application.
func TestOIDCPresetsAvailable(t *testing.T) {
	paths := map[string]string{
		"argocd": "/auth/callback", "grafana-oauth": "/login/generic_oauth", "harbor": "/c/oidc/callback",
		"portainer-oidc": "/", "rancher-oidc": "/verify-auth",
	}
	got := map[string]string{}
	for _, p := range All() {
		if p.SSOMode != ModeOIDC {
			assert.Empty(t, p.OIDCRedirectPath, p.Name)
			assert.Nil(t, p.PKCE, p.Name)
			continue
		}
		got[p.Name] = p.OIDCRedirectPath
		assert.Nil(t, p.PKCE, "%s: PKCE is required", p.Name)
		assert.Equal(t, &RoleMap{Target: "claim:groups"}, p.RoleMap, p.Name)
		for _, part := range []string{
			"the issuer shown on this page", "the client ID shown on this page", "secret is shown once", "Rotate secret",
			"openid", "profile", "email", "groups", "PKCE", "docs/idp.md",
		} {
			assert.Contains(t, p.LaunchHint, part, p.Name)
		}
		assert.NotContains(t, p.LaunchHint, "<", "%s: the page fills no such placeholder", p.Name)
		assert.NotContains(t, p.LaunchHint, "#", "%s: the hint is one text, not a command and a script", p.Name)
	}
	assert.Equal(t, paths, got)
	// the names of the applications' own settings
	for name, parts := range map[string][]string{
		"argocd":         {"set url", "enablePKCEAuthentication", "3.1 or later", "switch Require PKCE off"},
		"grafana-oauth":  {"use_pkce", "root_url", "role_attribute_path"},
		"harbor":         {"2.13 or later", "switch Require PKCE off"},
		"portainer-oidc": {"Resource URL", "userinfo", "Redirect URL", "last /", "switch Require PKCE off"},
		"rancher-oidc":   {"Enable PKCE (S256)"},
	} {
		for _, part := range parts {
			assert.Contains(t, get(t, name).LaunchHint, part, name)
		}
	}
}

const validOIDC = `{"name":"x","display_name":"X","sso_mode":"oidc","inject":{"credential":"none"},"oidc_redirect_path":"/callback","default_port":443,"category":"applications"}`

// refused parses each case and expects an error that names the field.
func refused(t *testing.T, field string, cases map[string]string) {
	t.Helper()
	for name, in := range cases {
		_, err := parse("x", []byte(in))
		assert.ErrorContains(t, err, field, name)
	}
}

func TestPresetRedirectPathValidation(t *testing.T) {
	for _, path := range []string{"/", "/callback", "/" + strings.Repeat("a", 255)} {
		p, err := parse("x", []byte(with(validOIDC, `"oidc_redirect_path":"`+path+`"`)))
		require.NoError(t, err, path)
		assert.Equal(t, path, p.OIDCRedirectPath)
	}
	path := func(s string) string { return with(validOIDC, `"oidc_redirect_path":"`+s+`"`) }
	refused(t, "oidc_redirect_path", map[string]string{
		"oidc without a path": path(""),
		"not from the root":   path("callback"),
		"another origin":      path("https://x.example.test/callback"),
		"query":               path("/callback?a=1"),
		"fragment":            path("/callback#a"),
		"over 256":            path("/" + strings.Repeat("a", 256)),
		"token with a path":   with(minimal, `"oidc_redirect_path":"/callback"`),
		"jwt with a path":     with(minimal, `"sso_mode":"jwt","oidc_redirect_path":"/callback"`),
	})
}

func TestPresetPKCEField(t *testing.T) {
	p, err := parse("x", []byte(validOIDC))
	require.NoError(t, err)
	assert.Nil(t, p.PKCE, "absent: the client requires PKCE")
	p, err = parse("x", []byte(with(validOIDC, `"pkce":false`)))
	require.NoError(t, err)
	require.NotNil(t, p.PKCE)
	assert.False(t, *p.PKCE)
	refused(t, "pkce", map[string]string{
		"token mode": with(minimal, `"pkce":false`),
		"jwt mode":   with(minimal, `"sso_mode":"jwt","pkce":true`),
	})
}

// A role never takes the place of a claim that says who the user is or what
// the token is for; the list of groups is the one claim it may replace.
func TestPresetClaimNames(t *testing.T) {
	jwt := with(minimal, `"sso_mode":"jwt"`)
	target := func(base, name string) string { return with(base, `"role_map":{"target":"claim:`+name+`"}`) }
	for _, base := range []string{jwt, validOIDC} {
		for _, name := range []string{"role", "groups"} {
			_, err := parse("x", []byte(target(base, name)))
			require.NoError(t, err, name)
		}
		for _, name := range []string{
			"iss", "sub", "aud", "exp", "iat", "nbf", "jti", "nonce", "azp", "sid", "at_hash", "auth_time", "amr", "acr",
			"org_id", "email", "name",
		} {
			refused(t, "role_map.target", map[string]string{name: target(base, name)})
		}
	}
}
