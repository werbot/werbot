package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// siteAssertionTTL is the lifetime of a site's X-Werbot-Jwt-Assertion.
const siteAssertionTTL = 300 * time.Second

// siteSecret is a new JWT assertion of open session sessionID of gw's
// instance on site resource res: only with site.UsesJWT, res still in gw's pool and
// the policy still letting its member (or agent) reach res; sid is the
// session's app session, else the session.
func (c tunnelCredentials) siteSecret(ctx context.Context, gw tunnel.Gateway, sessionID uuid.UUID, open session.OpenSession, res inventory.Resource) (tunnel.Secret, time.Time, error) {
	cfg, _ := res.Config.(*sitev1.Config)
	switch {
	case !site.UsesJWT(cfg):
		return tunnel.Secret{}, time.Time{}, errNotRefreshable
	case res.GatewayID == nil || *res.GatewayID != gw.ID:
		return tunnel.Secret{}, time.Time{}, fmt.Errorf("resource of another pool: %w", apperr.ErrPermissionDenied)
	case c.mcp.keys == nil:
		return tunnel.Secret{}, time.Time{}, errMCPNotServed
	}
	agent, err := c.agentOf(ctx, gw.OrgID, open.UserID, open.AgentRunID)
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	s := tunnel.SessionStart{OrgID: gw.OrgID, UserID: open.UserID, ClientIP: open.ClientIP}
	if err := c.reaches(ctx, s, agent, res.ID); err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	sid := sessionID
	if open.AppSessionID != nil {
		sid = *open.AppSessionID
	}
	return c.siteAssertion(ctx, gw.OrgID, open.UserID, sid, agent, res.ID, cfg)
}

// siteAssertion signs a JWT of userID (an agent's sponsor, with the agent
// and run) for resourceID: aud urn:werbot:resource:<id>, sid, the claims cfg
// lists in jwt_claims (email, groups) and the role claim of its preset.
func (c tunnelCredentials) siteAssertion(ctx context.Context, orgID, userID, sid uuid.UUID, agent *tunnel.AgentRef, resourceID uuid.UUID, cfg *sitev1.Config) (tunnel.Secret, time.Time, error) {
	jti, err := uuid.NewV7()
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	iat := time.Now().Unix()
	exp := iat + int64(siteAssertionTTL/time.Second)
	claims := map[string]any{"iss": c.mcp.issuer, "sub": userID.String(), "aud": "urn:werbot:resource:" + resourceID.String(),
		"sid": sid.String(), "iat": iat, "exp": exp, "jti": jti.String()}
	if agent != nil {
		claims["agent"], claims["run"] = agent.AgentID.String(), agent.RunID.String()
	}
	if len(cfg.GetJwtClaims()) > 0 {
		u, err := c.ids.UserClaims(ctx, orgID, userID)
		if err != nil {
			return tunnel.Secret{}, time.Time{}, err
		}
		for _, name := range cfg.GetJwtClaims() {
			switch name {
			case "email":
				claims["email"] = u.Email
			case "groups":
				claims["groups"] = append([]string{}, u.Groups...)
			}
		}
	}
	if err := c.roleClaim(ctx, claims, orgID, userID, cfg); err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	jwt, err := c.mcp.keys.SignJWT(claims)
	if err != nil {
		return tunnel.Secret{}, time.Time{}, err
	}
	return tunnel.Secret{Kind: "assertion", Value: []byte(jwt)}, time.Unix(exp, 0), nil
}

// roleClaim adds the role of userID in orgID's application to claims: the
// claim the preset of cfg maps roles to, by the user's teams.
func (c tunnelCredentials) roleClaim(ctx context.Context, claims map[string]any, orgID, userID uuid.UUID, cfg *sitev1.Config) error {
	p, _ := site.PresetOf(cfg)
	if p.RoleMap == nil {
		return nil
	}
	claim, ok := strings.CutPrefix(p.RoleMap.Target, "claim:")
	if !ok {
		return nil
	}
	teams, err := c.ids.UserTeams(ctx, orgID, userID)
	if err != nil {
		return err
	}
	if role := site.AppRole(cfg, p, teams); role != "" {
		claims[claim] = role
	}
	return nil
}
