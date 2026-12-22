package app

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/google/uuid"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// errNotSite has the text of session's refusal of a type without an address.
var errNotSite = fmt.Errorf("resource is not an application: %w", apperr.ErrInvalidArgument)

// idpApps is oauth.Apps: what the authorization server knows about the
// applications that sign their users in through it.
type idpApps struct{ s *services }

// App is a site of the organization that has an address.
func (a idpApps) App(ctx context.Context, orgID, resourceID uuid.UUID) (oauth.App, error) {
	res, err := a.s.Inventory.Get(ctx, orgID, resourceID)
	if err != nil {
		return oauth.App{}, err
	}
	if _, ok := res.Config.(*sitev1.Config); !ok {
		return oauth.App{}, errNotSite
	}
	origin, err := a.s.Sessions.AppOrigin(ctx, orgID, resourceID)
	return oauth.App{Origin: origin, RedirectPath: "/", PKCE: true}, err
}

// Access is the rule that opens the application itself (appAccess).
func (a idpApps) Access(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr) error {
	return appAccess{a.s.Policy}.CheckConnect(ctx, orgID, userID, resourceID, ip)
}

// Claims are the email, name and team names of a member of the organization.
func (a idpApps) Claims(ctx context.Context, orgID, userID, _ uuid.UUID) (map[string]any, error) {
	c, err := a.s.Identity.UserClaims(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"email": c.Email, "name": c.Name, "groups": c.Groups}, nil
}
