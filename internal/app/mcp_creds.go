package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tunnel"
)

// assertionTTL is the lifetime of an X-Werbot-Assertion.
const assertionTTL = 900 * time.Second

// Refusals of the mcp credential RPCs: the member has no upstream token (the
// gateway refuses the session with this text, which werbot connect and an
// agent's tool error show), the session's credential has no newer version,
// this server issues no member credentials (mcpCreds not set).
var (
	errUpstreamNotConnected = connect.NewError(connect.CodeFailedPrecondition, errors.New("mcp upstream not connected"))
	errNotRefreshable       = connect.NewError(connect.CodeFailedPrecondition, errors.New("credential cannot be refreshed"))
	errMCPNotServed         = connect.NewError(connect.CodeUnavailable, errors.New("mcp credentials not served"))
)

// mcpCreds issues the upstream credentials of mcp sessions: members' OAuth
// access tokens through up, assertions signed by keys with iss = issuer.
// webURL is, with issuer, an own URL no workload JWT may name as audience.
// bearer verifies the access tokens of app sessions (nil: none are taken).
type mcpCreds struct {
	up     *credential.Upstream
	keys   *oauth.Keys
	issuer string
	webURL string
	bearer identity.BearerVerifier
}

// workloadIssuer is the iss of workload JWTs, "" when none are signed.
func (m mcpCreds) workloadIssuer() string {
	if m.keys == nil {
		return ""
	}
	return m.issuer
}

// RefreshCredential implements tunnel.CredentialRefresher: a forced new
// credential of open session sessionID of gw's instance whose resource, still
// in gw's pool, is an mcp resource with auth_mode oauth or assertion, or a
// site resource with jwt (siteSecret).
func (c tunnelCredentials) RefreshCredential(ctx context.Context, gw tunnel.Gateway, sessionID uuid.UUID) (tunnel.Secret, time.Time, error) {
	open, err := c.sessions.OpenSession(ctx, gw.OrgID, gw.InstanceID, sessionID)
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	res, err := c.inv.Get(ctx, gw.OrgID, open.ResourceID)
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	if res.Type == site.TypeName {
		return c.siteSecret(ctx, gw, sessionID, open, res)
	}
	if mode := authMode(res); mode != mcp.AuthOAuth && mode != mcp.AuthAssertion {
		return tunnel.Secret{}, time.Time{}, errNotRefreshable
	}
	if res.GatewayID == nil || *res.GatewayID != gw.ID {
		return tunnel.Secret{}, time.Time{}, fmt.Errorf("resource of another pool: %w", apperr.ErrPermissionDenied)
	}
	s := tunnel.SessionStart{OrgID: gw.OrgID, UserID: open.UserID, ResourceID: open.ResourceID, ClientIP: open.ClientIP, AgentRunID: open.AgentRunID}
	return c.mcpSecret(ctx, s, res, true)
}

// authMode is the auth_mode of an mcp resource; "" for any other type.
func authMode(r inventory.Resource) string {
	cfg, ok := r.Config.(*mcpv1.Config)
	if r.Type != mcp.TypeName || !ok {
		return ""
	}
	return cfg.GetAuthMode()
}

// mcpSecret is the upstream credential of session s on mcp resource res by
// its auth_mode, and when it expires (zero: never): none nothing, headers
// the stored headers, oauth and assertion a credential of the member
// (memberSecret). An oauth_client_secret never leaves.
func (c tunnelCredentials) mcpSecret(ctx context.Context, s tunnel.SessionStart, res inventory.Resource, force bool) (tunnel.Secret, time.Time, error) {
	switch authMode(res) {
	case mcp.AuthHeaders:
		sec, err := c.primary(ctx, s.OrgID, res.ID)
		if err != nil || sec.Kind != string(connector.CredentialHeaders) {
			return tunnel.Secret{}, time.Time{}, err
		}
		return sec, time.Time{}, nil
	case mcp.AuthOAuth, mcp.AuthAssertion:
		return c.memberSecret(ctx, s, res, force)
	}
	return tunnel.Secret{}, time.Time{}, nil
}

// memberSecret is the credential of the member of session s (an agent's
// sponsor) on res, an oauth or assertion resource: the member's access token
// (force: a new one) or a new signed assertion. The server's own access
// decision must reach res first: the gateway names the member.
func (c tunnelCredentials) memberSecret(ctx context.Context, s tunnel.SessionStart, res inventory.Resource, force bool) (tunnel.Secret, time.Time, error) {
	if c.mcp.up == nil || c.mcp.keys == nil {
		return tunnel.Secret{}, time.Time{}, errMCPNotServed
	}
	agent, err := c.agentOf(ctx, s.OrgID, s.UserID, s.AgentRunID)
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	if err := c.reaches(ctx, s, agent, res.ID); err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	if authMode(res) == mcp.AuthAssertion {
		return c.assertion(ctx, s.OrgID, s.UserID, agent, res.Config.(*mcpv1.Config))
	}
	token, exp, err := c.mcp.up.AccessToken(ctx, s.OrgID, s.UserID, res.ID, force)
	if errors.Is(err, credential.ErrUpstreamNotConnected) {
		return tunnel.Secret{}, time.Time{}, errUpstreamNotConnected
	}
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	return tunnel.Secret{Kind: "bearer", Value: []byte(token)}, exp, nil
}

// reaches refuses resourceID unless the policy lets the member of s (a
// person) or agent (sponsor ∩ agent) connect to it from s.ClientIP now.
func (c tunnelCredentials) reaches(ctx context.Context, s tunnel.SessionStart, agent *tunnel.AgentRef, resourceID uuid.UUID) error {
	var ok bool
	if agent != nil {
		rs, err := c.pol.AgentResources(ctx, s.OrgID, agent.AgentID, s.ClientIP, time.Time{})
		if err != nil {
			return err
		}
		_, ok = rs[resourceID]
	} else {
		ids, err := c.pol.AccessibleResources(ctx, s.OrgID, s.UserID, s.ClientIP, time.Time{})
		if err != nil {
			return err
		}
		ok = slices.Contains(ids, resourceID)
	}
	if !ok {
		return fmt.Errorf("mcp resource not accessible: %w", apperr.ErrPermissionDenied)
	}
	return nil
}

// agentOf is agent run runID of its sponsor userID; nil for a person. A run
// that may not act, or of another sponsor, is refused.
func (c tunnelCredentials) agentOf(ctx context.Context, orgID, userID uuid.UUID, runID *uuid.UUID) (*tunnel.AgentRef, error) {
	if runID == nil {
		return nil, nil
	}
	run, err := c.agents.CheckRun(ctx, orgID, *runID)
	if err != nil {
		return nil, err
	}
	if run.SponsorID != userID {
		return nil, fmt.Errorf("agent run of another sponsor: %w", apperr.ErrPermissionDenied)
	}
	return &tunnel.AgentRef{AgentID: run.AgentID, RunID: run.ID}, nil
}

// assertion signs a new X-Werbot-Assertion of userID for the audience of
// cfg (never a stored claim), with the agent and run of an agent's session.
func (c tunnelCredentials) assertion(ctx context.Context, orgID, userID uuid.UUID, agent *tunnel.AgentRef, cfg *mcpv1.Config) (tunnel.Secret, time.Time, error) {
	u, err := c.ids.Profile(principal.With(ctx, principal.Principal{UserID: userID, OrgID: orgID}))
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	jti, err := uuid.NewV7()
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	iat := time.Now().Unix()
	exp := iat + int64(assertionTTL/time.Second)
	claims := map[string]any{"iss": c.mcp.issuer, "sub": userID.String(), "email": u.Email, "aud": mcp.Audience(cfg),
		"iat": iat, "nbf": iat, "exp": exp, "jti": jti.String()}
	if agent != nil {
		claims["agent"], claims["run"] = agent.AgentID.String(), agent.RunID.String()
	}
	jwt, err := c.mcp.keys.SignJWT(claims)
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	return tunnel.Secret{Kind: "assertion", Value: []byte(jwt)}, time.Unix(exp, 0), nil
}
