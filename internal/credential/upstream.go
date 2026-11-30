package credential

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/safehttp"
)

// Timing of upstream OAuth: how long an authorization may take, how early
// a token is refreshed and the bound of every call to the upstream.
const (
	UpstreamStateTTL    = 10 * time.Minute
	UpstreamRefreshSkew = time.Minute
	UpstreamHTTPTimeout = 10 * time.Second
)

// Paths of the client metadata document and of the redirect URI.
const (
	clientDocumentPath = "/oauth/mcp-client"
	callbackPath       = "/api/mcp-upstream/callback"
	authModeOAuth      = "oauth" // mcp.AuthOAuth; credential does not import the type
)

// ErrUpstreamNotConnected means the member has no usable token for the resource.
var ErrUpstreamNotConnected = fmt.Errorf("mcp upstream not connected: %w", apperr.ErrFailedPrecondition)

// UpstreamConfig is where Werbot is reached: the client metadata document
// lives at PublicURL, the redirect URI at WebURL. HTTPClient is for tests
// only; nil is safehttp.NewClient(UpstreamHTTPTimeout).
type UpstreamConfig struct {
	PublicURL, WebURL string
	HTTPClient        *http.Client
}

// MCPUpstream is an mcp resource as upstream OAuth needs it.
type MCPUpstream struct {
	ID                            uuid.UUID
	Name, URL, AuthMode, ClientID string
	Scopes                        []string
}

// MCPResources reads mcp resources (inventory and the mcp config).
type MCPResources interface {
	MCPUpstream(ctx context.Context, orgID, resourceID uuid.UUID) (MCPUpstream, error)
	// OAuthUpstreams are the mcp resources with auth_mode oauth.
	OAuthUpstreams(ctx context.Context, orgID uuid.UUID) ([]MCPUpstream, error)
}

// Accessible lists the resources a user may connect to.
type Accessible interface {
	AccessibleResources(ctx context.Context, orgID, userID uuid.UUID, ip netip.Addr, at time.Time) ([]uuid.UUID, error)
}

// Connection is the state of a member's token for one oauth resource.
type Connection struct {
	ResourceID   uuid.UUID
	ResourceName string
	Connected    bool
	ExpiresAt    *time.Time
	Scopes       []string
}

// Upstream connects members to the authorization servers of mcp resources
// and keeps their tokens, sealed, one row per member and resource.
type Upstream struct {
	s     *Service
	res   MCPResources
	acc   Accessible
	cfg   UpstreamConfig
	httpc *http.Client
}

// NewUpstream returns the upstream OAuth client of s. Its HTTP client never
// follows a redirect, whatever cfg.HTTPClient says.
func NewUpstream(s *Service, res MCPResources, acc Accessible, cfg UpstreamConfig) *Upstream {
	c := safehttp.NewClient(UpstreamHTTPTimeout)
	if cfg.HTTPClient != nil {
		cp := *cfg.HTTPClient
		cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		c = &cp
	}
	return &Upstream{s: s, res: res, acc: acc, cfg: cfg, httpc: c}
}

func (u *Upstream) clientID() string {
	return strings.TrimRight(u.cfg.PublicURL, "/") + clientDocumentPath
}
func (u *Upstream) redirectURI() string { return strings.TrimRight(u.cfg.WebURL, "/") + callbackPath }

// clientMetadata is Werbot as a public client (CIMD and DCR).
func (u *Upstream) clientMetadata() oauthex.ClientRegistrationMetadata {
	return oauthex.ClientRegistrationMetadata{
		ClientName: "Werbot", ClientURI: u.cfg.WebURL, RedirectURIs: []string{u.redirectURI()},
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
		TokenEndpointAuthMethod: "none",
	}
}

// ClientMetadataHandler serves the client ID metadata document; the mux
// routes only GET /oauth/mcp-client to it.
func (u *Upstream) ClientMetadataHandler() http.Handler {
	doc, err := json.Marshal(struct {
		ClientID string `json:"client_id"`
		oauthex.ClientRegistrationMetadata
	}{u.clientID(), u.clientMetadata()})
	if err != nil {
		panic(err) // strings only: never fails
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(doc)
	})
}

// target returns an oauth mcp resource p may connect to; an inaccessible
// one is ErrNotFound whatever its type.
func (u *Upstream) target(ctx context.Context, p principal.Principal, resourceID uuid.UUID) (MCPUpstream, error) {
	ids, err := u.acc.AccessibleResources(ctx, p.OrgID, p.UserID, clientip.From(ctx), time.Time{})
	if err != nil {
		return MCPUpstream{}, err
	}
	if !slices.Contains(ids, resourceID) {
		return MCPUpstream{}, fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	res, err := u.res.MCPUpstream(ctx, p.OrgID, resourceID)
	if err != nil {
		return MCPUpstream{}, err
	}
	if res.AuthMode != authModeOAuth {
		return MCPUpstream{}, fmt.Errorf("%w: resource does not use oauth", apperr.ErrFailedPrecondition)
	}
	return res, nil
}

// ListConnections lists the oauth resources p may connect to, by name, with
// p's token state.
func (u *Upstream) ListConnections(ctx context.Context, p principal.Principal) ([]Connection, error) {
	ups, err := u.res.OAuthUpstreams(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	ids, err := u.acc.AccessibleResources(ctx, p.OrgID, p.UserID, clientip.From(ctx), time.Time{})
	if err != nil {
		return nil, err
	}
	var rows []dbq.ListUpstreamTokensRow
	err = u.s.tx(ctx, p.OrgID, func(st Store, _ pgx.Tx) (err error) {
		rows, err = st.ListUpstreamTokens(ctx, dbq.ListUpstreamTokensParams{OrgID: p.OrgID, UserID: p.UserID})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := []Connection{}
	for _, up := range ups {
		if !slices.Contains(ids, up.ID) {
			continue
		}
		c := Connection{ResourceID: up.ID, ResourceName: up.Name}
		if i := slices.IndexFunc(rows, func(r dbq.ListUpstreamTokensRow) bool { return r.ResourceID == up.ID }); i >= 0 {
			c.Connected, c.ExpiresAt, c.Scopes = true, &rows[i].ExpiresAt, rows[i].Scopes
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Connection) int { return strings.Compare(a.ResourceName, b.ResourceName) })
	return out, nil
}

// Disconnect deletes p's token for the resource; none stored is not an error.
func (u *Upstream) Disconnect(ctx context.Context, p principal.Principal, resourceID uuid.UUID) error {
	return u.s.tx(ctx, p.OrgID, func(st Store, tx pgx.Tx) error {
		n, err := st.DeleteUpstreamToken(ctx, dbq.DeleteUpstreamTokenParams{OrgID: p.OrgID, UserID: p.UserID, ResourceID: resourceID})
		if err != nil || n == 0 {
			return err
		}
		return upstreamAudit(ctx, tx, p.OrgID, &p.UserID, resourceID, "mcp_upstream.disconnect", nil)
	})
}

// upstreamAudit records action on resourceID by actor (nil: the system);
// data holds ids and reasons only, never a token.
func upstreamAudit(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, actor *uuid.UUID, resourceID uuid.UUID, action string, extra map[string]any) error {
	data := map[string]any{"resource_id": resourceID.String()}
	maps.Copy(data, extra)
	e := auditlog.Event{OrgID: &orgID, ActorKind: "system", Action: action, TargetType: "resource",
		TargetID: resourceID.String(), IP: clientip.From(ctx), Data: data}
	if actor != nil {
		e.ActorUserID, e.ActorKind = actor, "user"
	}
	return auditlog.Write(ctx, tx, e)
}
