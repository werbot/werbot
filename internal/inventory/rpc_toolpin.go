package inventory

import (
	"context"
	"encoding/hex"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// MCPToolHandler serves MCPToolService: owners and admins read the tool pins
// of mcp resources and decide them; the composition root gates ApprovePin
// and BlockPin behind a fresh MFA.
type MCPToolHandler struct {
	werbotv1connect.UnimplementedMCPToolServiceHandler
	svc    *Service
	frozen func(ctx context.Context, orgID uuid.UUID) bool
}

// NewMCPToolHandler returns the Connect handler for MCPToolService. frozen reports
// whether the plan of an organization is frozen; only ApprovePin asks.
func NewMCPToolHandler(s *Service, frozen func(ctx context.Context, orgID uuid.UUID) bool) *MCPToolHandler {
	return &MCPToolHandler{svc: s, frozen: frozen}
}

// ListPins lists the pins of a resource by tool.
func (h *MCPToolHandler) ListPins(ctx context.Context, req *connect.Request[werbotv1.ListPinsRequest]) (*connect.Response[werbotv1.ListPinsResponse], error) {
	org, err := admin(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID(req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	pins, err := h.svc.ListToolPins(ctx, org, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	out := make([]*werbotv1.MCPToolPin, len(pins))
	for i, p := range pins {
		out[i] = pinToProto(p)
	}
	return connect.NewResponse(&werbotv1.ListPinsResponse{Pins: out}), nil
}

// ApprovePin approves the version of a tool whose hex hash the admin saw.
func (h *MCPToolHandler) ApprovePin(ctx context.Context, req *connect.Request[werbotv1.ApprovePinRequest]) (*connect.Response[werbotv1.ApprovePinResponse], error) {
	hash, err := hex.DecodeString(req.Msg.GetHash())
	if err != nil || len(hash) != 32 {
		hash = nil
	}
	pin, err := h.decide(ctx, req.Msg.GetResourceId(), req.Msg.GetTool(), PinApproved, hash)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&werbotv1.ApprovePinResponse{Pin: pin}), nil
}

// BlockPin blocks a tool whatever its version.
func (h *MCPToolHandler) BlockPin(ctx context.Context, req *connect.Request[werbotv1.BlockPinRequest]) (*connect.Response[werbotv1.BlockPinResponse], error) {
	pin, err := h.decide(ctx, req.Msg.GetResourceId(), req.Msg.GetTool(), PinBlocked, nil)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&werbotv1.BlockPinResponse{Pin: pin}), nil
}

// decide checks the caller and the ids, then decides the pin; an approval
// without a valid hash is InvalidArgument.
func (h *MCPToolHandler) decide(ctx context.Context, resourceID, tool, status string, hash []byte) (*werbotv1.MCPToolPin, error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	id, err := parseID(resourceID)
	if err == nil && status == PinApproved && hash == nil {
		err = fmt.Errorf("invalid hash: %w", apperr.ErrInvalidArgument)
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	// asked here, before the transaction that locks the pin
	frozen := status == PinApproved && h.frozen(ctx, p.OrgID)
	pin, err := h.svc.DecideToolPin(ctx, p, id, tool, status, hash, frozen)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return pinToProto(pin), nil
}

func pinToProto(p ToolPin) *werbotv1.MCPToolPin {
	return &werbotv1.MCPToolPin{Tool: p.Tool, Status: p.Status, Description: p.Description, InputSchemaJson: string(p.InputSchema),
		Hash: hex.EncodeToString(p.Hash), ReadOnlyHint: p.ReadOnlyHint, FirstSeenAt: timestamppb.New(p.FirstSeenAt),
		ChangedAt: tsPtr(p.ChangedAt), DecidedBy: rpcid.String(p.DecidedBy), DecidedAt: tsPtr(p.DecidedAt)}
}
