package system

import (
	"context"
	"math"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/principal"
)

// LicenseHandler implements werbotv1connect.LicenseServiceHandler: the
// license covers the installation, so every method is for instance admins.
type LicenseHandler struct{ l *Licenses }

// NewLicenseHandler returns the LicenseService of l.
func NewLicenseHandler(l *Licenses) *LicenseHandler { return &LicenseHandler{l: l} }

// requireInstanceAdmin returns the principal of an instance admin.
func requireInstanceAdmin(ctx context.Context) (principal.Principal, error) {
	if err := principal.RequireInstanceAdmin(ctx); err != nil {
		return principal.Principal{}, err
	}
	return principal.Require(ctx)
}

// GetLicense returns the installed license; whom it admits manages it.
func (h *LicenseHandler) GetLicense(ctx context.Context, _ *connect.Request[werbotv1.GetLicenseRequest]) (*connect.Response[werbotv1.GetLicenseResponse], error) {
	if err := principal.RequireInstanceAdmin(ctx); err != nil {
		return nil, apperr.ToConnect(err)
	}
	info, err := h.l.Get(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.GetLicenseResponse{License: licenseToProto(info), CanManage: true}), nil
}

// SetLicense verifies and stores a license token.
func (h *LicenseHandler) SetLicense(ctx context.Context, req *connect.Request[werbotv1.SetLicenseRequest]) (*connect.Response[werbotv1.SetLicenseResponse], error) {
	p, err := requireInstanceAdmin(ctx)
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
	p, err := requireInstanceAdmin(ctx)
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
