package oauth

import (
	"context"
	"errors"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/platform/secretbox"
)

// errNoFlow answers the steps of a flow this server does not serve.
var errNoFlow = errors.New("oauth: flow not supported")

// storage is the op.Storage (and op.DeviceAuthorizationStorage,
// op.TokenExchangeStorage) of the provider: keys, the werbot-cli client,
// health, the agent runs of the token exchange (agents nil: not served),
// the IdP check of a refresh (idpCheck nil: none), the MCP resource of URL
// clients ("": none served) and the applications (apps nil: their clients are
// not served; box opens their secrets, users checks the members that sign in).
type storage struct {
	pool        *pgxpool.Pool
	keys        *Keys
	client      cliClient
	agents      Agents
	idpCheck    func(ctx context.Context, orgID, userID uuid.UUID) error
	endRuns     func(ctx context.Context, tx pgx.Tx, ids []uuid.UUID, revokeReason string) error
	mcpResource string
	apps        Apps
	box         *secretbox.Box
	users       Users
}

// endSessionRuns ends the agent runs of the CLI session id that tx revoked
// for revokeReason (Config.EndSessionRuns).
func (s *storage) endSessionRuns(ctx context.Context, tx pgx.Tx, id uuid.UUID, revokeReason string) error {
	if s.endRuns == nil {
		return nil
	}
	return s.endRuns(ctx, tx, []uuid.UUID{id}, revokeReason)
}

// The device grant is advertised only while storage implements this.
var _ op.DeviceAuthorizationStorage = (*storage)(nil)

// Health implements op.Storage.
func (s *storage) Health(ctx context.Context) error { return s.pool.Ping(ctx) }

// SigningKey implements op.AuthStorage: the key that signs now.
func (s *storage) SigningKey(context.Context) (op.SigningKey, error) {
	return s.keys.Signing(time.Now()), nil
}

// SignatureAlgorithms implements op.AuthStorage: ES256 only.
func (*storage) SignatureAlgorithms(context.Context) ([]jose.SignatureAlgorithm, error) {
	return []jose.SignatureAlgorithm{jose.ES256}, nil
}

// KeySet implements op.AuthStorage: the public signing keys (JWKS).
func (s *storage) KeySet(context.Context) ([]op.Key, error) {
	all := s.keys.All()
	set := make([]op.Key, len(all))
	for i, k := range all {
		set[i] = publicKey{k}
	}
	return set, nil
}

// GetClientByClientID implements op.OPStorage: werbot-cli, application
// clients while they are served, and client_id URLs while MCP is. A URL
// client is never fetched here: on /oauth/authorize it is the document
// withReqInfo resolved, elsewhere (the callback, the token endpoint) a client
// without redirect_uris.
func (s *storage) GetClientByClientID(ctx context.Context, clientID string) (op.Client, error) {
	if clientID == ClientCLI {
		return s.client, nil
	}
	if strings.HasPrefix(clientID, AppClientPrefix) {
		return s.appOpClient(ctx, clientID)
	}
	if s.mcpResource == "" {
		return nil, oidc.ErrInvalidClient().WithDescription("unknown client")
	}
	if md := requestInfo(ctx).cimd; md != nil && md.ClientID == clientID {
		return cimdClient{cliClient: s.client, md: md}, nil
	}
	if _, err := ValidateClientIDURL(clientID); err != nil {
		return nil, oidc.ErrInvalidClient().WithDescription("unknown client")
	}
	return cimdClient{cliClient: s.client, md: &ClientMetadata{ClientID: clientID, Kind: ClientKindCIMD}}, nil
}

// AuthorizeClientIDSecret implements op.OPStorage: werbot-cli has no secret.
// op authenticates the token exchange client only this way, so the exchange
// alone accepts werbot-cli with an empty secret, and nobody else; outside it
// an application client proves its secret. Everything else is refused.
func (s *storage) AuthorizeClientIDSecret(ctx context.Context, clientID, secret string) error {
	exchange := requestInfo(ctx).exchange
	if exchange && clientID == ClientCLI && secret == "" {
		return nil
	}
	if !exchange && strings.HasPrefix(clientID, AppClientPrefix) {
		return s.authorizeAppClient(ctx, clientID, secret)
	}
	return oidc.ErrInvalidClient().WithDescription("client secrets are not supported")
}

// TerminateSession implements op.AuthStorage: the CLI ends its session with
// /oauth/revoke; end_session has nothing to end.
func (*storage) TerminateSession(context.Context, string, string) error { return nil }

// SetUserinfoFromScopes implements op.OPStorage: op copies the userinfo into
// the ID token, sub included, so it carries only sub, except for an application.
func (s *storage) SetUserinfoFromScopes(ctx context.Context, info *oidc.UserInfo, userID, clientID string, _ []string) error {
	if strings.HasPrefix(clientID, AppClientPrefix) {
		return s.appIDTokenInfo(ctx, info, userID, clientID)
	}
	info.Subject = userID
	return nil
}

// SetUserinfoFromToken implements op.OPStorage: userinfo carries only sub,
// except for an application's access token.
func (s *storage) SetUserinfoFromToken(ctx context.Context, info *oidc.UserInfo, tokenID, subject, _ string) error {
	if strings.HasPrefix(tokenID, appTokenPrefix) {
		return s.appUserinfo(ctx, info, tokenID, subject)
	}
	info.Subject = subject
	return nil
}

// SetIntrospectionFromToken implements op.OPStorage: every token is
// active: false for every client that authenticates.
func (*storage) SetIntrospectionFromToken(context.Context, *oidc.IntrospectionResponse, string, string, string) error {
	return errNoFlow
}

// GetPrivateClaimsFromScopes implements op.OPStorage: no claims from scopes.
func (*storage) GetPrivateClaimsFromScopes(context.Context, string, string, []string) (map[string]any, error) {
	return nil, nil
}

// GetKeyByIDAndClientID implements op.OPStorage: no JWT profile grant.
func (*storage) GetKeyByIDAndClientID(context.Context, string, string) (*jose.JSONWebKey, error) {
	return nil, errNoFlow
}

// ValidateJWTProfileScopes implements op.OPStorage: no JWT profile grant.
func (*storage) ValidateJWTProfileScopes(context.Context, string, []string) ([]string, error) {
	return nil, errNoFlow
}
