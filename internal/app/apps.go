package app

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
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

// mountApps mounts AppService.
func mountApps(mux *http.ServeMux, s *services, opts connect.HandlerOption) {
	mux.Handle(werbotv1connect.NewAppServiceHandler(session.NewAppHandler(s.Sessions, appAccess{s.Policy}), opts))
}
