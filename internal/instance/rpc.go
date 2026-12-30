package instance

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// Handler serves InstanceService.
type Handler struct{ svc *Service }

// NewHandler returns the InstanceService of s.
func NewHandler(s *Service) *Handler { return &Handler{svc: s} }

// ListOrganizations lists the organizations, oldest first.
func (h *Handler) ListOrganizations(ctx context.Context, req *connect.Request[werbotv1.ListOrganizationsRequest]) (*connect.Response[werbotv1.ListOrganizationsResponse], error) {
	orgs, next, err := h.svc.ListOrganizations(ctx, int(req.Msg.GetPage()), int(req.Msg.GetPageSize()))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListOrganizationsResponse{NextPage: int32(next)} //nolint:gosec // a page number
	for _, o := range orgs {
		res.Organizations = append(res.Organizations, toProto(o))
	}
	return connect.NewResponse(res), nil
}

// CreateOrganization creates an organization and invites its owner.
func (h *Handler) CreateOrganization(ctx context.Context, req *connect.Request[werbotv1.InstanceServiceCreateOrganizationRequest]) (*connect.Response[werbotv1.InstanceServiceCreateOrganizationResponse], error) {
	o, err := h.svc.CreateOrganization(ctx, req.Msg.GetName(), req.Msg.GetOwnerEmail())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.InstanceServiceCreateOrganizationResponse{Organization: toProto(o)}), nil
}

// SuspendOrganization suspends or, with close_reading, blocks an organization.
func (h *Handler) SuspendOrganization(ctx context.Context, req *connect.Request[werbotv1.SuspendOrganizationRequest]) (*connect.Response[werbotv1.SuspendOrganizationResponse], error) {
	if err := h.svc.SuspendOrganization(ctx, req.Msg.GetOrgId(), req.Msg.GetCloseReading()); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.SuspendOrganizationResponse{}), nil
}

// ResumeOrganization makes a suspended, blocked or deleted organization active again.
func (h *Handler) ResumeOrganization(ctx context.Context, req *connect.Request[werbotv1.ResumeOrganizationRequest]) (*connect.Response[werbotv1.ResumeOrganizationResponse], error) {
	if err := h.svc.ResumeOrganization(ctx, req.Msg.GetOrgId()); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.ResumeOrganizationResponse{}), nil
}

// DeleteOrganization marks an organization for deletion.
func (h *Handler) DeleteOrganization(ctx context.Context, req *connect.Request[werbotv1.InstanceServiceDeleteOrganizationRequest]) (*connect.Response[werbotv1.InstanceServiceDeleteOrganizationResponse], error) {
	purge, err := h.svc.DeleteOrganization(ctx, req.Msg.GetOrgId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.InstanceServiceDeleteOrganizationResponse{PurgeAfter: timestamppb.New(purge)}), nil
}

// GetInstanceSettings returns the settings of the installation.
func (h *Handler) GetInstanceSettings(ctx context.Context, _ *connect.Request[werbotv1.GetInstanceSettingsRequest]) (*connect.Response[werbotv1.GetInstanceSettingsResponse], error) {
	set, err := h.svc.Settings(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.GetInstanceSettingsResponse{Settings: settingsToProto(set)}), nil
}

// UpdateInstanceSettings writes the settings named by update_mask.
func (h *Handler) UpdateInstanceSettings(ctx context.Context, req *connect.Request[werbotv1.UpdateInstanceSettingsRequest]) (*connect.Response[werbotv1.UpdateInstanceSettingsResponse], error) {
	set, err := h.svc.UpdateSettings(ctx, Settings{OrgCreation: req.Msg.GetSettings().GetOrgCreation()}, req.Msg.GetUpdateMask().GetPaths())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.UpdateInstanceSettingsResponse{Settings: settingsToProto(set)}), nil
}

// ListInstanceAudit lists the events of the installation, newest first.
func (h *Handler) ListInstanceAudit(ctx context.Context, req *connect.Request[werbotv1.ListInstanceAuditRequest]) (*connect.Response[werbotv1.ListInstanceAuditResponse], error) {
	p, err := admin(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	from, fromErr := rpcid.OptionalTime(req.Msg.GetFrom())
	to, toErr := rpcid.OptionalTime(req.Msg.GetTo())
	if err := errors.Join(fromErr, toErr); err != nil {
		return nil, apperr.ToConnect(err)
	}
	events, next, err := h.svc.audit.ListInstanceEvents(ctx, p, req.Msg.GetAction(), from, to, int(req.Msg.GetPage()), int(req.Msg.GetPageSize()))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.ListInstanceAuditResponse{Events: events, NextPage: int32(next)}), nil //nolint:gosec // a page number
}

// DeleteUser deletes a user account.
func (h *Handler) DeleteUser(ctx context.Context, req *connect.Request[werbotv1.DeleteUserRequest]) (*connect.Response[werbotv1.DeleteUserResponse], error) {
	if err := h.svc.DeleteUser(ctx, req.Msg.GetEmail()); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DeleteUserResponse{}), nil
}

// ListInstanceAdmins lists the instance admins, the oldest account first.
func (h *Handler) ListInstanceAdmins(ctx context.Context, req *connect.Request[werbotv1.ListInstanceAdminsRequest]) (*connect.Response[werbotv1.ListInstanceAdminsResponse], error) {
	admins, next, err := h.svc.ListAdmins(ctx, int(req.Msg.GetPage()), int(req.Msg.GetPageSize()))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListInstanceAdminsResponse{NextPage: int32(next)} //nolint:gosec // a page number
	for _, a := range admins {
		res.Admins = append(res.Admins, &werbotv1.InstanceAdmin{Id: a.ID.String(), Name: a.Name, Login: a.Login, Email: a.Email, CanManage: a.CanManage})
	}
	return connect.NewResponse(res), nil
}

// RemoveInstanceAdmin takes the right of an instance admin away.
func (h *Handler) RemoveInstanceAdmin(ctx context.Context, req *connect.Request[werbotv1.RemoveInstanceAdminRequest]) (*connect.Response[werbotv1.RemoveInstanceAdminResponse], error) {
	if err := h.svc.RemoveAdmin(ctx, req.Msg.GetUserId()); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.RemoveInstanceAdminResponse{}), nil
}

// OrgHandler serves OrganizationService.CreateOrganization.
type OrgHandler struct{ svc *Service }

// NewOrgHandler returns the CreateOrganization method of OrganizationService.
func NewOrgHandler(s *Service) *OrgHandler { return &OrgHandler{svc: s} }

// CreateOrganization creates an organization of the caller.
func (h *OrgHandler) CreateOrganization(ctx context.Context, req *connect.Request[werbotv1.CreateOrganizationRequest]) (*connect.Response[werbotv1.CreateOrganizationResponse], error) {
	id, err := h.svc.CreateOwnOrganization(ctx, req.Msg.GetName())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.CreateOrganizationResponse{
		Organization: &werbotv1.Organization{Id: id.String(), Name: req.Msg.GetName()}}), nil
}

func toProto(o Organization) *werbotv1.InstanceOrganization {
	out := &werbotv1.InstanceOrganization{Id: o.ID.String(), Name: o.Name, State: o.State,
		CreatedAt: timestamppb.New(o.CreatedAt), Members: o.Members, Active_30D: o.Active30d}
	if o.ParentID != nil {
		out.ParentId = o.ParentID.String()
	}
	return out
}

func settingsToProto(s Settings) *werbotv1.InstanceSettings {
	return &werbotv1.InstanceSettings{OrgCreation: s.OrgCreation}
}
