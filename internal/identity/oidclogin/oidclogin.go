// Package oidclogin signs members in with OpenID Connect identity providers
// (zitadel/oidc/v3 rp): the login routes under /api/oidc/, the IdP store and
// IdentityProviderService. Accounts are linked by verified email only.
package oidclogin

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity"
)

// DefaultScopes are asked of an IdP stored without scopes: the standard ones
// only, since some IdPs (Keycloak) refuse a scope they do not know.
var DefaultScopes = []string{"openid", "email", "profile"}

// Config holds the RP settings from the server configuration. HashKey and
// BlockKey sign and encrypt the login cookies (state, PKCE verifier, nonce,
// next): SHA-256("werbot-oidc-hash" ‖ WERBOT_SECRET_KEY) and
// SHA-256("werbot-oidc-block" ‖ WERBOT_SECRET_KEY). SecureCookies is false
// only for WERBOT_ENV=development, which also allows http:// issuers.
type Config struct {
	WebURL        string
	SecureCookies bool
	HashKey       []byte
	BlockKey      []byte
	HTTPClient    *http.Client // nil: a client with a 10 s timeout
}

// redirectURI is the callback the IdPs redirect to.
func (c Config) redirectURI() string { return c.WebURL + "/api/oidc/callback" }

// IdP is an OIDC identity provider of an organization.
type IdP struct { //nolint:revive // name fixed by contract
	ID, OrgID                            uuid.UUID
	Name, Issuer, ClientID, ClientSecret string
	Scopes                               []string
	Mapping                              []identity.ClaimMapping
	AllowSignup, Enabled                 bool
	CreatedAt                            time.Time
}

// Link is a member's identity at an IdP; Refresh is the opened refresh token.
type Link struct {
	IdPID, OrgID, UserID uuid.UUID //nolint:revive // name fixed by contract
	Subject, Refresh     string
}

// IdPStore is what the login routes and idp.recheck need of the store.
type IdPStore interface { //nolint:revive // name fixed by contract
	// Get returns the IdP id of any organization with its secret opened; without
	// the secret, beside the error, when that fails.
	Get(ctx context.Context, id uuid.UUID) (IdP, error)
	// Lookup returns the user linked to subject at idpID of orgID; ok false without a link.
	Lookup(ctx context.Context, orgID, idpID uuid.UUID, subject string) (userID uuid.UUID, ok bool, err error)
	// Link records l in tx at a login: l.Refresh is sealed and stored, "" keeps the stored token.
	Link(ctx context.Context, tx pgx.Tx, l Link) error
	// StaleLinks claims links with a refresh token not checked for olderThan,
	// oldest first: each is returned to one caller, then waits olderThan again.
	// The links returned beside an error are claimed too and to be checked.
	StaleLinks(ctx context.Context, olderThan time.Duration, limit int) ([]Link, error)
	// UserStaleLinks claims the links of userID in orgID with a refresh token not checked for olderThan,
	// as StaleLinks does.
	UserStaleLinks(ctx context.Context, orgID, userID uuid.UUID, olderThan time.Duration) ([]Link, error)
	// UpdateLink records a check at checkedAt; refresh nil keeps the token, "" drops it.
	UpdateLink(ctx context.Context, l Link, refresh *string, checkedAt time.Time) error
	// RevokeLink drops the refresh token the IdP refused and audits idp.recheck.revoke.
	RevokeLink(ctx context.Context, l Link) error
}
