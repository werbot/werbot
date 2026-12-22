package app

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
)

// appAccess is session.AccessChecker over the policy: the user may open an
// application they may connect to. A denial is ErrNotFound, as for a
// resource of another organization; one that only a fresh second factor
// lifts passes: the gateway decides it with the factor of the login.
type appAccess struct{ policy *policy.Service }

func (a appAccess) CheckConnect(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr) error {
	d, err := a.policy.CheckAccess(ctx, orgID, userID, resourceID, ip, time.Time{}, 0)
	if err != nil {
		return err
	}
	if !policy.Reachable(d) {
		return fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	return nil
}

// headerSSOCheck is session.HeaderSSOCheck over the stored config of a site
// and the kind of its primary credential, never its value.
func headerSSOCheck(inv *inventory.Service, creds *credential.Service) session.HeaderSSOCheck {
	return func(ctx context.Context, orgID, resourceID uuid.UUID) (bool, error) {
		res, err := inv.Get(ctx, orgID, resourceID)
		if err != nil {
			return false, err
		}
		cfg, ok := res.Config.(*sitev1.Config)
		if !ok {
			return false, nil
		}
		kinds, err := creds.Kinds(ctx, orgID, []uuid.UUID{resourceID}, credential.SlotPrimary)
		return err == nil && site.HeaderSSOUnverified(cfg, kinds[resourceID]), err
	}
}

// appService is AppService: opening applications (session) and their OIDC
// clients (the authorization server).
type appService struct {
	*session.AppHandler
	*oauth.AppClientHandler
}

// mountApps mounts AppService; provider serves the OIDC clients.
func mountApps(mux *http.ServeMux, s *services, provider *oauth.Provider, opts connect.HandlerOption) {
	s.Sessions.SetHeaderSSOCheck(headerSSOCheck(s.Inventory, s.Credential))
	svc := appService{session.NewAppHandler(s.Sessions, appAccess{s.Policy}), oauth.NewAppClientHandler(provider)}
	mux.Handle(werbotv1connect.NewAppServiceHandler(svc, opts))
}
