package oauth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// claimClientKind is the private claim of an MCP access token: its client kind.
const claimClientKind = "werbot_client_kind"

// VerifyMCPAccessToken checks an MCP client's access token without the
// database: as VerifyAccessToken, but aud exactly [MCPResource], act.sub
// agent:<uuid> required and no werbot_run. Its scope and client kind are
// reported in Claims for the caller to check. Without MCPResource every
// token fails. Any failure is ErrUnauthenticated.
func (p *Provider) VerifyMCPAccessToken(ctx context.Context, raw string) (Claims, error) {
	if NonObjectClaims(raw) {
		return Claims{}, fmt.Errorf("access token: %w", apperr.ErrUnauthenticated)
	}
	c, err := op.VerifyAccessToken[*oidc.AccessTokenClaims](ctx, raw, p.verifier)
	if err != nil || p.mcpResource == "" || !slices.Equal(c.Audience, []string{p.mcpResource}) {
		return Claims{}, fmt.Errorf("access token: %w", apperr.ErrUnauthenticated)
	}
	org, _ := c.Claims[claimOrg].(string)
	kind, _ := c.Claims[claimClientKind].(string)
	user, err1 := parseID(c.Subject)
	sess, err2 := parseID(c.JWTID)
	orgID, err3 := parseID(org)
	agent, err4 := mcpAgent(c)
	if errors.Join(err1, err2, err3, err4) != nil {
		return Claims{}, fmt.Errorf("access token claims: %w", apperr.ErrUnauthenticated)
	}
	return Claims{
		UserID: user, OrgID: orgID, CLISessionID: sess, AgentID: &agent, Expiry: c.GetExpiration(),
		Audience: p.mcpResource, ClientKind: kind, Scopes: c.Scopes,
	}, nil
}

// mcpAgent reads the agent of act.sub (agent:<uuid>); an MCP token has no run.
func mcpAgent(c *oidc.AccessTokenClaims) (uuid.UUID, error) {
	if _, hasRun := c.Claims[claimRun]; hasRun || c.Actor == nil {
		return uuid.Nil, errors.New("an mcp token names its agent and no run")
	}
	name, isAgent := strings.CutPrefix(c.Actor.Subject, AgentScopePrefix)
	if !isAgent {
		return uuid.Nil, errors.New("invalid agent claim")
	}
	return parseID(name)
}

// tokenClaims are the private claims of a code or refresh access token: its
// organization and, for an MCP client session (agentID set), the agent as
// actor, the client kind and the scopes (op writes no scope claim); never a run.
func tokenClaims(org uuid.UUID, agentID *uuid.UUID, scopes []string) map[string]any {
	m := map[string]any{claimOrg: org.String()}
	if agentID != nil {
		m["act"] = map[string]any{"sub": AgentScopePrefix + agentID.String()}
		m[claimClientKind] = ClientKindCIMD
		m["scope"] = strings.Join(scopes, " ")
	}
	return m
}
