package oauth

import (
	"net/url"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
)

// cliClient is werbot-cli: public (no secret), native, loopback redirects
// (RFC 8252 §7.3: any port), authorization code, refresh, device and token
// exchange grants.
type cliClient struct{ webURL string }

func (cliClient) GetID() string { return ClientCLI }

func (cliClient) RedirectURIs() []string {
	return []string{"http://127.0.0.1/callback", "http://[::1]/callback"}
}

func (cliClient) PostLogoutRedirectURIs() []string    { return nil }
func (cliClient) ApplicationType() op.ApplicationType { return op.ApplicationTypeNative }
func (cliClient) AuthMethod() oidc.AuthMethod         { return oidc.AuthMethodNone }
func (cliClient) ResponseTypes() []oidc.ResponseType {
	return []oidc.ResponseType{oidc.ResponseTypeCode}
}
func (cliClient) AccessTokenType() op.AccessTokenType                          { return op.AccessTokenTypeJWT }
func (cliClient) IDTokenLifetime() time.Duration                               { return AccessTokenTTL }
func (cliClient) DevMode() bool                                                { return false }
func (cliClient) IDTokenUserinfoClaimsAssertion() bool                         { return false }
func (cliClient) ClockSkew() time.Duration                                     { return 0 }
func (cliClient) RestrictAdditionalIdTokenScopes() func([]string) []string     { return keepScopes } //nolint:revive // op.Client names it
func (cliClient) RestrictAdditionalAccessTokenScopes() func([]string) []string { return keepScopes }

func (cliClient) GrantTypes() []oidc.GrantType {
	return []oidc.GrantType{oidc.GrantTypeCode, oidc.GrantTypeRefreshToken, oidc.GrantTypeDeviceCode, oidc.GrantTypeTokenExchange}
}

// LoginURL is the consent page of the web UI (outside the proxied /oauth/).
func (c cliClient) LoginURL(id string) string {
	return c.webURL + "/cli/authorize?id=" + url.QueryEscape(id)
}

// IsScopeAllowed keeps mcp, which op would drop silently: CreateAuthRequest
// then refuses it for werbot-cli (invalid_scope) and requires it of a URL client.
func (cliClient) IsScopeAllowed(scope string) bool { return scope == ScopeMCP }

func keepScopes(scopes []string) []string { return scopes }

// cimdClient is a client_id URL: public, native (https redirects exact,
// loopback any port), the code and refresh grants only, consent on the same
// page as werbot-cli. On /oauth/authorize it carries the document's
// redirect_uris; everywhere else none (no fetch: issued tokens keep working
// without the document).
type cimdClient struct {
	cliClient
	md *ClientMetadata
}

func (c cimdClient) GetID() string          { return c.md.ClientID }
func (c cimdClient) RedirectURIs() []string { return c.md.RedirectURIs }

func (cimdClient) GrantTypes() []oidc.GrantType {
	return []oidc.GrantType{oidc.GrantTypeCode, oidc.GrantTypeRefreshToken}
}
