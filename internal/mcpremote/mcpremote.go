// Package mcpremote serves the remote MCP endpoint /mcp: an OAuth 2.1
// resource server over the go-sdk stateless Streamable HTTP handler, whose
// tools reach the gateway through the relay's internal entry. It imports no
// domain package: tokens, runs, rate limits and the server API come through
// the interfaces of Handler, wired in internal/app.
package mcpremote

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/relay"
)

const (
	// MaxBody is the largest request body /mcp reads.
	MaxBody = 2 << 20
	// ProtocolVersion is the MCP version whose header checks the go-sdk does;
	// older versions get the legacy check of checkHeaders.
	ProtocolVersion = "2026-07-28"
	// scopeMCP is the scope an access token needs for /mcp.
	scopeMCP = "mcp"
	// clientKindCIMD is the client kind of an MCP access token.
	clientKindCIMD = "cimd"

	defaultRate = 600 // requests per minute and client session
)

// Config is the endpoint's configuration.
type Config struct {
	PublicURL, WebURL string // the server's and the web UI's base URLs
	RatePerMinute     int    // requests per minute and client session; 0: 600
	// Allow reports whether key may make another request of limit per window
	// (a rate counter over the pool; the server uses rate.AllowAsync); an
	// error refuses the request. Required.
	Allow   func(ctx context.Context, key string, limit int, window time.Duration) (bool, error)
	Metrics *metrics.Registry // nil: the tool call overhead is not measured
}

// Token is a verified MCP access token: its user, organization, client
// session and agent. It never holds the token itself.
type Token struct {
	OrgID, UserID, CLISessionID, AgentID uuid.UUID
	Audience, ClientKind                 string
	Scopes                               []string
	Expiry                               time.Time
}

// TokenVerifier verifies the MCP access tokens of /mcp.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, raw string) (Token, error)
}

// RunInfo is the agent run of a client session.
type RunInfo struct {
	RunID uuid.UUID
	Role  string // the sponsor's role in the organization
}

// Runs finds or starts the agent run of an MCP client session.
type Runs interface {
	RunForSession(ctx context.Context, orgID, cliSessionID uuid.UUID, client string) (RunInfo, error)
}

// Dialer opens the gateway streams of an agent run (*relay.Relay); ctx
// bounds only their setup.
type Dialer interface {
	Exec(ctx context.Context, p principal.Principal, resource, command string, toolCallID *uuid.UUID) (relay.Pipe, error)
	Stream(ctx context.Context, p principal.Principal, resource, target string) (net.Conn, error)
}

// Resource is the resource identifier of the endpoint: publicURL + "/mcp".
func Resource(publicURL string) string { return publicURL + "/mcp" }

// resourceMetadataURL is where the endpoint's protected resource metadata is.
func resourceMetadataURL(publicURL string) string {
	return publicURL + "/.well-known/oauth-protected-resource/mcp"
}

// Endpoint is the /mcp handler; Close releases its warm database sessions.
type Endpoint struct {
	http.Handler
	warm *mcpserver.WarmPool
}

// Close closes the warm db_query sessions of every run.
func (e *Endpoint) Close() error { return e.warm.Close() }

// Handler serves /mcp: the request guard, then one stateless go-sdk server
// whose tools run as the token's agent within its client session's run.
// An incomplete configuration (no Allow, verifier, runs or dialer) panics
// at startup rather than at the first request.
func Handler(cfg Config, v TokenVerifier, runs Runs, d Dialer, api mcpserver.AgentAPI, logger *slog.Logger) *Endpoint {
	if cfg.Allow == nil || v == nil || runs == nil || d == nil {
		panic("mcpremote: incomplete Handler config")
	}
	if logger == nil {
		logger = slog.Default()
	}
	b := remoteBackend{d: d, api: api}
	warm := mcpserver.NewWarmPool(b.Dial, mcpserver.WarmIdle)
	opts := mcpserver.ServerOptions{BeforeCall: beforeCall(runs, logger), Warm: warm, Logger: logger}
	if cfg.Metrics != nil {
		opts.Overhead = cfg.Metrics.Histogram("werbot_mcp_tool_overhead_seconds", "MCP tool call overhead outside tool execution, seconds",
			[]float64{50e-6, 100e-6, 250e-6, 500e-6, 1e-3, 2.5e-3, 5e-3, 10e-3, 25e-3, 50e-3})
	}
	srv := mcpserver.NewServer(b, opts)
	sdk := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, DisableLocalhostProtection: true, // the Origin guard replaces it
		MaxRequestBodyBytes: MaxBody, PropagateRequestCancellation: true, Logger: logger})
	return &Endpoint{Handler: newGuard(cfg, v, sdk), warm: warm}
}

// ResourceMetadataHandler serves the protected resource metadata of the
// endpoint (RFC 9728), at its well-known path and at the root one.
func ResourceMetadataHandler(cfg Config) http.Handler {
	return auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: Resource(cfg.PublicURL), AuthorizationServers: []string{cfg.PublicURL},
		ScopesSupported: []string{scopeMCP}, BearerMethodsSupported: []string{"header"}, ResourceName: "Werbot"})
}
