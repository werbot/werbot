package oauth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
)

// TestAppRequestAudience: an application's tokens are for the application
// alone, never for the API.
func TestAppRequestAudience(t *testing.T) {
	audience := func(kind, clientID string) []string {
		return (&authRequest{GetAuthRequestRow: dbq.GetAuthRequestRow{ClientKind: kind, ClientID: clientID}}).GetAudience()
	}
	assert.Equal(t, []string{Audience}, audience(ClientKindCLI, ClientCLI))
	assert.Equal(t, []string{"wapp_x"}, audience(ClientKindApp, "wapp_x"))
}

// TestAppOpClient: an application client is confidential, has the code grant
// only and tokens of five minutes; besides the standard scopes it has groups.
func TestAppOpClient(t *testing.T) {
	c := appClient{AppClient: AppClient{ClientID: "wapp_x", RedirectURIs: []string{"https://a.example.test/cb"}}, webURL: "https://ui.example.test"}
	assert.True(t, op.IsConfidentialType(c))
	assert.Equal(t, oidc.AuthMethodBasic, c.AuthMethod())
	assert.Equal(t, []oidc.GrantType{oidc.GrantTypeCode}, c.GrantTypes())
	assert.Equal(t, []oidc.ResponseType{oidc.ResponseTypeCode}, c.ResponseTypes())
	assert.Equal(t, op.AccessTokenTypeJWT, c.AccessTokenType())
	assert.Equal(t, AppTokenTTL, c.IDTokenLifetime())
	assert.True(t, c.IDTokenUserinfoClaimsAssertion())
	assert.True(t, c.IsScopeAllowed(scopeGroups))
	assert.False(t, c.IsScopeAllowed(ScopeMCP))
}
