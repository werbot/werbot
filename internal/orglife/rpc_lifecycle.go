package orglife

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// LifecycleHandler serves the deletion and the restore of OrganizationService.
type LifecycleHandler struct{ life *Lifecycle }

// NewLifecycleHandler returns the Connect methods of an owner over l.
func NewLifecycleHandler(l *Lifecycle) *LifecycleHandler { return &LifecycleHandler{life: l} }

// DeleteOrganization marks the organization of the caller for deletion.
func (h *LifecycleHandler) DeleteOrganization(ctx context.Context, req *connect.Request[werbotv1.DeleteOrganizationRequest]) (*connect.Response[werbotv1.DeleteOrganizationResponse], error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	purgeAfter, err := h.life.Delete(ctx, p, req.Msg.GetConfirmName())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DeleteOrganizationResponse{PurgeAfter: timestamppb.New(purgeAfter)}), nil
}

// RestoreOrganization takes the deletion back.
func (h *LifecycleHandler) RestoreOrganization(ctx context.Context, _ *connect.Request[werbotv1.RestoreOrganizationRequest]) (*connect.Response[werbotv1.RestoreOrganizationResponse], error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.life.Restore(ctx, p); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.RestoreOrganizationResponse{}), nil
}
