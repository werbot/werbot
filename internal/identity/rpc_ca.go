package identity

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// CAHandler serves CAService: the organization's CAs and the AS key.
type CAHandler struct{ svc *Service }

// NewCAHandler returns the Connect handler for CAService.
func NewCAHandler(s *Service) *CAHandler { return &CAHandler{svc: s} }

func caToProto(ca CA) *werbotv1.OrgCA {
	out := &werbotv1.OrgCA{
		Purpose: ca.Purpose, Generation: int32(ca.Generation), //nolint:gosec // org_ca.generation is an int column
		PublicKey: ca.PublicKey, NextPublicKey: ca.NextPublicKey, RotationState: ca.RotationState,
		HostsPending: int32(ca.HostsPending), //nolint:gosec // bounded by the hosts of one organization
		KeyStore:     ca.KeyStore, NextKeyStore: ca.NextKeyStore,
	}
	if ca.RotationStartedAt != nil {
		out.RotationStartedAt = timestamppb.New(*ca.RotationStartedAt)
	}
	return out
}

// ListCAs returns the user, target and host CAs, creating them on first use in an
// active organization, and the AS key for instance admins.
func (h *CAHandler) ListCAs(ctx context.Context, _ *connect.Request[werbotv1.ListCAsRequest]) (*connect.Response[werbotv1.ListCAsResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	cas, err := h.svc.ListCAs(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	out := make([]*werbotv1.OrgCA, len(cas))
	for i, ca := range cas {
		out[i] = caToProto(ca)
	}
	return connect.NewResponse(&werbotv1.ListCAsResponse{Cas: out}), nil
}

// StartRotation starts rotating the CA of the requested purpose.
func (h *CAHandler) StartRotation(ctx context.Context, req *connect.Request[werbotv1.StartRotationRequest]) (*connect.Response[werbotv1.StartRotationResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	ca, err := h.svc.StartRotation(ctx, p, req.Msg.GetPurpose(), req.Msg.GetKeyStore())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.StartRotationResponse{Ca: caToProto(ca)}), nil
}

// FinishRotation finishes the rotation of the CA of the requested purpose.
func (h *CAHandler) FinishRotation(ctx context.Context, req *connect.Request[werbotv1.FinishRotationRequest]) (*connect.Response[werbotv1.FinishRotationResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	ca, err := h.svc.FinishRotation(ctx, p, req.Msg.GetPurpose(), req.Msg.GetForce())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.FinishRotationResponse{Ca: caToProto(ca)}), nil
}
