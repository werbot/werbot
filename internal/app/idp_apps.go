package app

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"

	"github.com/google/uuid"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// errNotSite has the text of session's refusal of a type without an address.
var errNotSite = fmt.Errorf("resource is not an application: %w", apperr.ErrInvalidArgument)

// idpApps is oauth.Apps: what the authorization server knows about the
// applications that sign their users in through it.
type idpApps struct{ s *services }

// config is the config of a site of the organization.
func (a idpApps) config(ctx context.Context, orgID, resourceID uuid.UUID) (*sitev1.Config, error) {
	res, err := a.s.Inventory.Get(ctx, orgID, resourceID)
	if err != nil {
		return nil, err
	}
	cfg, ok := res.Config.(*sitev1.Config)
	if !ok {
		return nil, errNotSite
	}
	return cfg, nil
}

// App is a site of the organization that has an address.
func (a idpApps) App(ctx context.Context, orgID, resourceID uuid.UUID) (oauth.App, error) {
	cfg, err := a.config(ctx, orgID, resourceID)
	if err != nil {
		return oauth.App{}, err
	}
	p, _ := site.PresetOf(cfg)
	app := clientDefaults(p)
	app.Origin, err = a.s.Sessions.AppOrigin(ctx, orgID, resourceID)
	return app, err
}

// clientDefaults are what a new client of a site with the preset p starts
// with: the redirect path and PKCE rule of p, else "/" and PKCE.
func clientDefaults(p presets.Preset) oauth.App {
	return oauth.App{RedirectPath: cmp.Or(p.OIDCRedirectPath, "/"), PKCE: p.PKCE == nil || *p.PKCE}
}

// Access is the rule that opens the application itself (appAccess).
func (a idpApps) Access(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr) error {
	return appAccess{a.s.Policy}.CheckConnect(ctx, orgID, userID, resourceID, ip)
}

// Claims are the email, name and team names of a user, and the role claim of
// the application's oidc preset. It answers for a disabled member too: the
// caller asks for the membership first (identity.Membership).
func (a idpApps) Claims(ctx context.Context, orgID, userID, resourceID uuid.UUID) (map[string]any, error) {
	cfg, err := a.config(ctx, orgID, resourceID)
	if err != nil {
		return nil, err
	}
	c, err := a.s.Identity.UserClaims(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	return oidcClaims(cfg, c, func() ([]uuid.UUID, error) { return a.s.Identity.UserTeams(ctx, orgID, userID) })
}

// oidcClaims are the claims of the user c in the application of cfg; teams
// lists the user's teams, for the role of an oidc preset.
func oidcClaims(cfg *sitev1.Config, c identity.UserClaims, teams func() ([]uuid.UUID, error)) (map[string]any, error) {
	claim, role, err := site.RoleClaim(cfg, presets.ModeOIDC, teams)
	if err != nil {
		return nil, err
	}
	claims := map[string]any{"email": c.Email, "name": c.Name, "groups": c.Groups}
	putRole(claims, claim, role)
	return claims, nil
}

// putRole puts the role of an application into claims: "groups" is a list,
// empty without a role, any other claim the role itself; an empty claim
// changes nothing.
func putRole(claims map[string]any, claim, role string) {
	switch claim {
	case "":
	case "groups":
		groups := []string{}
		if role != "" {
			groups = append(groups, role)
		}
		claims[claim] = groups
	default:
		claims[claim] = role
	}
}
