package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/orglife/orgkey"
)

// Provider is the authorization server: discovery, JWKS and the /oauth/
// endpoints. mcpResource and clients are set only while URL clients are
// served; agents creates their agents at consent. apps is nil while
// application clients are not served; appKeys seals their secrets.
type Provider struct {
	handler     http.Handler
	pool        *pgxpool.Pool
	users       Users
	agents      Agents
	clients     ClientResolver
	apps        Apps
	appKeys     *orgkey.Keys
	issuer      string
	webURL      string
	mcpResource string
	verifier    *op.AccessTokenVerifier
	st          *storage // ends the runs of a revoked profile
}

// New builds the provider. Every endpoint lives under /oauth/; op's login
// callback is /oauth/authorize/callback. An http issuer is allowed only as
// such (op.WithAllowInsecure iff the scheme is http). agents serves the token
// exchange; with nil the exchange is unsupported_grant_type.
func New(pool *pgxpool.Pool, keys *Keys, users Users, agents Agents, cfg Config) (*Provider, error) {
	if cfg.Apps != nil && cfg.AppKeys == nil {
		return nil, errors.New("oauth: Config.Apps needs Config.AppKeys")
	}
	c := &op.Config{
		CryptoKey:             keys.CryptoKey(),
		CodeMethodS256:        true,
		AuthMethodPost:        true, // application clients; the others have no secret
		GrantTypeRefreshToken: true,
		DeviceAuthorization: op.DeviceAuthorizationConfig{
			Lifetime: 10 * time.Minute, PollInterval: DevicePollInterval,
			UserFormURL: cfg.WebURL + "/device", UserCode: op.UserCodeBase20,
		},
	}
	opts := []op.Option{
		op.WithCustomAuthEndpoint(op.NewEndpoint("oauth/authorize")),
		op.WithCustomTokenEndpoint(op.NewEndpoint("oauth/token")),
		op.WithCustomDeviceAuthorizationEndpoint(op.NewEndpoint("oauth/device_authorization")),
		op.WithCustomKeysEndpoint(op.NewEndpoint("oauth/keys")),
		op.WithCustomRevocationEndpoint(op.NewEndpoint("oauth/revoke")),
		op.WithCustomUserinfoEndpoint(op.NewEndpoint("oauth/userinfo")),
		op.WithCustomIntrospectionEndpoint(op.NewEndpoint("oauth/introspect")),
		op.WithCustomEndSessionEndpoint(op.NewEndpoint("oauth/end_session")),
		// No CORS: the CLI does not need it and the UI reaches /oauth/ same-origin.
		op.WithCORSOptions(nil),
	}
	if u, err := url.Parse(cfg.Issuer); err == nil && u.Scheme == "http" {
		opts = append(opts, op.WithAllowInsecure())
	}
	st := &storage{pool: pool, keys: keys, client: cliClient{webURL: cfg.WebURL}, agents: agents, idpCheck: cfg.IdPCheck, endRuns: cfg.EndSessionRuns, apps: cfg.Apps, appKeys: cfg.AppKeys, users: users}
	clients := cfg.Clients
	if cfg.MCPResource != "" && clients != nil {
		st.mcpResource = cfg.MCPResource
	} else {
		clients = nil
	}
	o, err := op.NewProvider(c, st, op.StaticIssuer(cfg.Issuer), opts...)
	if err != nil {
		return nil, err
	}
	meta, err := discovery(o, st, cfg.Issuer)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/", o)
	mux.Handle("/oauth/userinfo", userinfoUnauthorized(o))
	// RFC 8414 metadata: the same document as openid-configuration. Any
	// method: no request reaches op's own (unmerged) document.
	mux.HandleFunc(oidc.DiscoveryEndpoint, meta)
	mux.HandleFunc("/.well-known/oauth-authorization-server", meta)
	logins := []string{st.client.LoginURL(""), appClient{webURL: cfg.WebURL}.LoginURL("")}
	return &Provider{
		handler: postOnly(withReqInfo(clients, st, refuseNonObjectClaims(withIss(cfg.Issuer, logins, limitToken(pool, busyAnswer(mux)))))),
		pool:    pool, users: users, agents: agents, clients: clients, webURL: cfg.WebURL, mcpResource: st.mcpResource,
		apps: cfg.Apps, appKeys: cfg.AppKeys, issuer: cfg.Issuer,
		verifier: op.NewAccessTokenVerifier(cfg.Issuer, kidKeySet{keys}, op.WithSupportedAccessTokenSigningAlgorithms(string(jose.ES256))),
		st:       st,
	}, nil
}

// Handler serves /.well-known/openid-configuration,
// /.well-known/oauth-authorization-server and /oauth/* (bodies up to 64 KiB,
// tokens whose claims are not a JSON object refused, credentialPaths for POST
// only, /oauth/token rate limited per client IP).
func (p *Provider) Handler() http.Handler { return p.handler }

// discovery serves the metadata document built once: op's, plus RFC 9207
// iss support and, while URL clients are served, CIMD support and scope mcp.
// No registration_endpoint: there is no dynamic client registration.
func discovery(o *op.Provider, st *storage, issuer string) (http.HandlerFunc, error) {
	d := op.CreateDiscoveryConfig(op.ContextWithIssuer(context.Background(), issuer), o, st)
	if st.mcpResource != "" {
		d.ClientIDMetadataDocumentSupported = true
		d.ScopesSupported = append(d.ScopesSupported, ScopeMCP)
	}
	body, err := json.Marshal(struct {
		*oidc.DiscoveryConfiguration
		Iss bool `json:"authorization_response_iss_parameter_supported"`
	}{d, true})
	if err != nil {
		return nil, err
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}, nil
}
