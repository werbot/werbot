package oauth

import (
	"context"
	"net/url"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// scopeGroups asks for the groups claim.
const scopeGroups = "groups"

// appClient is an application client as op.Client: confidential, a web
// application with registered redirect_uris and the code grant only. Its
// claims go into the ID token whatever the scope. It shares nothing with
// cliClient, whose grants and scopes are not for applications.
type appClient struct {
	AppClient
	webURL string
}

var _ op.Client = appClient{}

func (c appClient) GetID() string                     { return c.ClientID }
func (c appClient) RedirectURIs() []string            { return c.AppClient.RedirectURIs }
func (appClient) PostLogoutRedirectURIs() []string    { return nil }
func (appClient) ApplicationType() op.ApplicationType { return op.ApplicationTypeWeb }
func (appClient) AuthMethod() oidc.AuthMethod         { return oidc.AuthMethodBasic }
func (appClient) ResponseTypes() []oidc.ResponseType {
	return []oidc.ResponseType{oidc.ResponseTypeCode}
}
func (appClient) GrantTypes() []oidc.GrantType                                 { return []oidc.GrantType{oidc.GrantTypeCode} }
func (appClient) AccessTokenType() op.AccessTokenType                          { return op.AccessTokenTypeJWT }
func (appClient) IDTokenLifetime() time.Duration                               { return AppTokenTTL }
func (appClient) DevMode() bool                                                { return false }
func (appClient) IDTokenUserinfoClaimsAssertion() bool                         { return true }
func (appClient) ClockSkew() time.Duration                                     { return 0 }
func (appClient) RestrictAdditionalIdTokenScopes() func([]string) []string     { return keepScopes } //nolint:revive // op.Client names it
func (appClient) RestrictAdditionalAccessTokenScopes() func([]string) []string { return keepScopes }

// LoginURL is the page of the web UI that approves the login without a screen.
func (c appClient) LoginURL(id string) string {
	return c.webURL + "/apps/authorize?id=" + url.QueryEscape(id)
}

// IsScopeAllowed keeps groups, which op would drop.
func (appClient) IsScopeAllowed(scope string) bool { return scope == scopeGroups }

// findAppClient is the application client clientID, ErrNotFound without one.
func (s *storage) findAppClient(ctx context.Context, clientID string) (AppClient, error) {
	var row dbq.OidcAppClient
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		row, err = dbq.New(tx).GetAppClientByClientID(ctx, clientID)
		return orNoAppClient(err)
	})
	return appClientOf(row), err
}

// appOpClient is the application client clientID for op: the one
// validAppAuthorize found on /oauth/authorize, elsewhere the stored one.
func (s *storage) appOpClient(ctx context.Context, clientID string) (op.Client, error) {
	if c := requestInfo(ctx).app; c != nil && c.ClientID == clientID {
		return appClient{AppClient: *c, webURL: s.client.webURL}, nil
	}
	if s.apps == nil {
		return nil, oidc.ErrInvalidClient().WithDescription("unknown client")
	}
	c, err := s.findAppClient(ctx, clientID)
	if err != nil {
		return nil, oidc.ErrInvalidClient().WithDescription("unknown client").WithParent(err)
	}
	return appClient{AppClient: c, webURL: s.client.webURL}, nil
}

// checkAppRequest sets the kind, nonce and scopes of an application's request
// a: openid is required, email, profile and groups are kept, the rest, also
// offline_access, is dropped. An application has no resource.
func checkAppRequest(ri *reqInfo, req *oidc.AuthRequest, a *authRequest) error {
	if !slices.Contains(req.Scopes, oidc.ScopeOpenID) {
		return oidc.ErrInvalidScope().WithDescription("scope openid required")
	}
	if !resourceOK(ri.resources, "", false) {
		return errInvalidTarget()
	}
	a.ClientKind = ClientKindApp
	for _, sc := range req.Scopes {
		switch sc {
		case oidc.ScopeOpenID, oidc.ScopeEmail, oidc.ScopeProfile, scopeGroups:
			a.Scopes = append(a.Scopes, sc)
		}
	}
	if req.Nonce != "" {
		a.Nonce = &req.Nonce
	}
	return nil
}
