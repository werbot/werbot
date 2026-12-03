package credential

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// maxUpstreamBody bounds every response body read from an upstream server.
const maxUpstreamBody = 64 << 10

// Client authentication at the token endpoint of a pre-registered client
// with a secret; "" is a public client.
const (
	authBasic = "client_secret_basic"
	authPost  = "client_secret_post"
)

func precondition(msg string) error { return fmt.Errorf("%w: %s", apperr.ErrFailedPrecondition, msg) }

// statusTransport cuts every response body at maxUpstreamBody and keeps the
// status of the last response: go-sdk discovery and registration errors do
// not expose it. One per call sequence; not safe for concurrent requests.
type statusTransport struct {
	base   http.RoundTripper
	status int
}

func (t *statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.status = 0
	res, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	t.status = res.StatusCode
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.LimitReader(res.Body, maxUpstreamBody), res.Body}
	return res, nil
}

// client returns a client of u.httpc whose transport records statuses.
func (u *Upstream) client() (*http.Client, *statusTransport) {
	c := *u.httpc
	t := &statusTransport{base: c.Transport}
	if t.base == nil {
		t.base = http.DefaultTransport
	}
	c.Transport = t
	return &c, t
}

// Connect starts p's authorization at the authorization server of an oauth
// mcp resource and returns the URL to send the browser to.
func (u *Upstream) Connect(ctx context.Context, p principal.Principal, resourceID uuid.UUID) (string, error) {
	res, err := u.target(ctx, p, resourceID)
	if err != nil {
		return "", err
	}
	prm, asm, err := u.discover(ctx, res.URL)
	if err != nil {
		return "", err
	}
	if !slices.Contains(asm.CodeChallengeMethodsSupported, "S256") {
		return "", precondition("upstream authorization server does not support PKCE S256")
	}
	clientID, method, err := u.register(ctx, res, asm)
	if err != nil {
		return "", err
	}
	verifier, challenge := pkce()
	st := upstreamState{Org: p.OrgID, User: p.UserID, Resource: res.ID, Verifier: verifier, ClientID: clientID,
		Issuer: asm.Issuer, Exp: time.Now().Add(upstreamStateTTL).Unix(),
		Scope: scopeOf(res, prm), Iss: asm.AuthorizationResponseIssParameterSupported, Auth: method,
		URL: res.URL, AuthMode: res.AuthMode, ConfClientID: res.ClientID}
	state, err := sealState(u.s.box, st)
	if err != nil {
		return "", err
	}
	return authorizeURL(asm.AuthorizationEndpoint, url.Values{"response_type": {"code"}, "client_id": {clientID},
		"redirect_uri": {u.redirectURI()}, "scope": {st.Scope}, "state": {state}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}, "resource": {res.URL}})
}

// discover fetches the protected resource metadata of resource and the
// metadata of its authorization server.
func (u *Upstream) discover(ctx context.Context, resource string) (*oauthex.ProtectedResourceMetadata, *oauthex.AuthServerMeta, error) {
	prm, err := u.resourceMetadata(ctx, resource)
	if err != nil {
		return nil, nil, err
	}
	asm, err := u.authServer(ctx, issuerOf(resource, prm))
	return prm, asm, err
}

// authorizeURL adds q to the authorization endpoint, dropping an empty scope.
func authorizeURL(endpoint string, q url.Values) (string, error) {
	e, err := url.Parse(endpoint)
	if err != nil {
		return "", precondition("upstream authorization endpoint is not a URL")
	}
	if q.Get("scope") == "" {
		q.Del("scope")
	}
	all := e.Query()
	maps.Copy(all, q)
	e.RawQuery = all.Encode()
	return e.String(), nil
}

// resourceMetadata fetches the protected resource metadata (RFC 9728) of
// resource: the path-specific URL, then the root one. A 4xx at both means
// none (nil); any other failure, a resource mismatch included, is an error.
func (u *Upstream) resourceMetadata(ctx context.Context, resource string) (*oauthex.ProtectedResourceMetadata, error) {
	r, err := url.Parse(resource)
	if err != nil {
		return nil, precondition("mcp url is not a URL")
	}
	const wellKnown = "/.well-known/oauth-protected-resource"
	urls := []string{r.Scheme + "://" + r.Host + wellKnown}
	if p := strings.TrimSuffix(r.EscapedPath(), "/"); p != "" {
		urls = slices.Insert(urls, 0, urls[0]+p)
	}
	for _, m := range urls {
		c, t := u.client()
		prm, err := oauthex.GetProtectedResourceMetadata(ctx, m, resource, c)
		if err == nil {
			return prm, nil
		}
		if t.status < 400 || t.status >= 500 {
			slog.WarnContext(ctx, "mcp upstream: resource metadata", "url", m, "err", err)
			return nil, fmt.Errorf("%w: upstream resource metadata failed: %d", apperr.ErrFailedPrecondition, t.status)
		}
	}
	return nil, nil
}

// issuerOf is the first authorization server of prm or, without one, the
// origin of resource (MCP 2025-03-26).
func issuerOf(resource string, prm *oauthex.ProtectedResourceMetadata) string {
	if prm != nil && len(prm.AuthorizationServers) > 0 {
		return prm.AuthorizationServers[0]
	}
	r, _ := url.Parse(resource) // parsed by resourceMetadata
	return r.Scheme + "://" + r.Host
}

// scopeOf is the oauth_scopes of res or else the scopes the resource metadata names.
func scopeOf(res MCPUpstream, prm *oauthex.ProtectedResourceMetadata) string {
	if len(res.Scopes) == 0 && prm != nil {
		return strings.Join(prm.ScopesSupported, " ")
	}
	return strings.Join(res.Scopes, " ")
}

// authServer fetches the metadata of issuer (RFC 8414, then OpenID); its
// issuer must be issuer.
func (u *Upstream) authServer(ctx context.Context, issuer string) (*oauthex.AuthServerMeta, error) {
	c, t := u.client()
	asm, err := auth.GetAuthServerMetadata(ctx, issuer, c)
	if err != nil {
		slog.WarnContext(ctx, "mcp upstream: authorization server metadata", "issuer", issuer, "err", err)
	}
	switch {
	case err != nil && strings.Contains(err.Error(), "does not match issuer"): // go-sdk v1.8.0 auth_meta.go
		return nil, precondition("upstream authorization server issuer mismatch")
	case err != nil:
		return nil, fmt.Errorf("%w: upstream authorization server metadata failed: %d", apperr.ErrFailedPrecondition, t.status)
	case asm == nil:
		return nil, precondition("upstream authorization server metadata not found")
	}
	return asm, nil
}

// register picks the client: the resource's oauth_client_id, else the client
// metadata document (served over https only), else dynamic registration of
// a public client. method is the client authentication of a pre-registered
// client per the server's metadata.
func (u *Upstream) register(ctx context.Context, res MCPUpstream, asm *oauthex.AuthServerMeta) (clientID, method string, err error) {
	switch {
	case res.ClientID != "":
		return res.ClientID, secretMethod(asm), nil
	case asm.ClientIDMetadataDocumentSupported && strings.HasPrefix(u.cfg.PublicURL, "https://"):
		return u.clientID(), "", nil
	case asm.RegistrationEndpoint != "":
		meta := u.clientMetadata()
		c, t := u.client()
		r, err := oauthex.RegisterClient(ctx, asm.RegistrationEndpoint, &meta, c)
		if err != nil { // its text echoes the server's body: never passed on
			return "", "", fmt.Errorf("%w: upstream client registration failed: %d", apperr.ErrFailedPrecondition, t.status)
		}
		if r.ClientSecret != "" {
			return "", "", precondition("upstream requires a confidential client; set oauth_client_id and oauth_client_secret")
		}
		return r.ClientID, "", nil
	}
	return "", "", precondition("upstream authorization server supports neither client metadata documents nor dynamic registration; set oauth_client_id")
}

// secretMethod is Basic when the server supports it (or names no method:
// RFC 8414 default), else the secret in the form.
func secretMethod(asm *oauthex.AuthServerMeta) string {
	if m := asm.TokenEndpointAuthMethodsSupported; len(m) == 0 || slices.Contains(m, authBasic) {
		return authBasic
	}
	return authPost
}
