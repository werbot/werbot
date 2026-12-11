package system

import (
	"context"
	"errors"
	"math"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/principal"
)

// LicenseHandler implements werbotv1connect.LicenseServiceHandler.
type LicenseHandler struct {
	l             *Licenses
	firstOrgOwner func(context.Context, principal.Principal) error
}

// NewLicenseHandler returns the LicenseService of l; firstOrgOwner refuses
// callers other than owners of the installation's first organization, the
// only ones who set and delete the license.
func NewLicenseHandler(l *Licenses, firstOrgOwner func(context.Context, principal.Principal) error) *LicenseHandler {
	return &LicenseHandler{l: l, firstOrgOwner: firstOrgOwner}
}

// requireOwner returns the owner principal; agent tokens are refused.
func requireOwner(ctx context.Context) (principal.Principal, error) {
	return refuseAgent(principal.RequireRole(ctx, principal.RoleOwner))
}

// requireManager returns the principal of an owner of the installation's
// first organization; agent tokens are refused.
func (h *LicenseHandler) requireManager(ctx context.Context) (principal.Principal, error) {
	p, err := requireOwner(ctx)
	if err == nil {
		err = h.firstOrgOwner(ctx, p)
	}
	return p, err
}

// canManage reports whether the owner p sets and deletes the license.
func (h *LicenseHandler) canManage(ctx context.Context, p principal.Principal) (bool, error) {
	err := h.firstOrgOwner(ctx, p)
	if errors.Is(err, apperr.ErrPermissionDenied) {
		return false, nil
	}
	return err == nil, err
}

// refuseAgent passes on a principal and its error, refusing agent tokens.
func refuseAgent(p principal.Principal, err error) (principal.Principal, error) {
	if err == nil && p.IsAgent() {
		err = apperr.ErrPermissionDenied
	}
	return p, err
}

// GetLicense returns the installed license to any owner, and whether the
// caller manages it.
func (h *LicenseHandler) GetLicense(ctx context.Context, _ *connect.Request[werbotv1.GetLicenseRequest]) (*connect.Response[werbotv1.GetLicenseResponse], error) {
	p, err := requireOwner(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	info, err := h.l.Get(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	canManage, err := h.canManage(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.GetLicenseResponse{License: licenseToProto(info), CanManage: canManage}), nil
}

// SetLicense verifies and stores a license token.
func (h *LicenseHandler) SetLicense(ctx context.Context, req *connect.Request[werbotv1.SetLicenseRequest]) (*connect.Response[werbotv1.SetLicenseResponse], error) {
	p, err := h.requireManager(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	info, err := h.l.Set(ctx, p, req.Msg.GetToken())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.SetLicenseResponse{License: licenseToProto(info)}), nil
}

// DeleteLicense removes the license.
func (h *LicenseHandler) DeleteLicense(ctx context.Context, _ *connect.Request[werbotv1.DeleteLicenseRequest]) (*connect.Response[werbotv1.DeleteLicenseResponse], error) {
	p, err := h.requireManager(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.l.Delete(ctx, p); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DeleteLicenseResponse{}), nil
}

// licenseToProto never carries the token or the signature.
func licenseToProto(info LicenseInfo) *werbotv1.License {
	out := &werbotv1.License{Status: string(info.State.Status), InstallationId: info.InstallationID.String()}
	if info.State.Status == license.StatusNone {
		return out
	}
	p := info.State.Payload
	out.LicenseId, out.Customer, out.Features = p.ID, p.Customer, p.Features
	out.IssuedAt, out.ExpiresAt = timestamppb.New(p.IssuedAt), timestamppb.New(p.ExpiresAt)
	out.Limits = limitsToProto(p.Limits)
	return out
}

func limitsToProto(l license.Limits) *werbotv1.LicenseLimits {
	return &werbotv1.LicenseLimits{ActiveUsers: clampInt32(l.ActiveUsers), ActiveAgents: clampInt32(l.ActiveAgents)}
}

// clampInt32 caps a non-negative license limit at the proto field's range.
func clampInt32(n int) int32 {
	return int32(min(n, math.MaxInt32)) //nolint:gosec // clamped to MaxInt32; limits are >= 0
}
