package supportaccess

import (
	"context"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// Handler serves SupportAccessService. The Service checks who may do what; that the
// second factor is fresh is checked before (freshMFAProcedures of internal/app).
type Handler struct{ svc *Service }

// NewHandler returns the SupportAccessService of s.
func NewHandler(s *Service) *Handler { return &Handler{svc: s} }

// RequestAccess asks for access to an organization, or starts an emergency access.
func (h *Handler) RequestAccess(ctx context.Context, req *connect.Request[werbotv1.RequestAccessRequest]) (*connect.Response[werbotv1.RequestAccessResponse], error) {
	m := req.Msg
	out, err := h.one(ctx, m.GetOrgId(), func(_ principal.Principal, org uuid.UUID) (Request, error) {
		return h.svc.RequestAccess(ctx, NewRequest{OrgID: org, Reason: m.GetReason(), Ticket: m.GetTicket(), Role: strings.ToLower(strings.TrimPrefix(m.GetRole().String(), "ROLE_")),
			Duration: m.GetDuration().AsDuration(), Emergency: m.GetEmergency()})
	})
	return respond(&werbotv1.RequestAccessResponse{Request: out}, err)
}

// ListRequests lists the requests to the caller's organization or those of the caller.
func (h *Handler) ListRequests(ctx context.Context, req *connect.Request[werbotv1.SupportAccessServiceListRequestsRequest]) (*connect.Response[werbotv1.SupportAccessServiceListRequestsResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	found, err := h.svc.List(ctx, p, req.Msg.GetMine(), req.Msg.GetStatus())
	res := &werbotv1.SupportAccessServiceListRequestsResponse{}
	for _, r := range found {
		res.Requests = append(res.Requests, toProto(r, p))
	}
	return respond(res, err)
}

// GetRequest returns a request to the caller's organization or one of the caller.
func (h *Handler) GetRequest(ctx context.Context, req *connect.Request[werbotv1.SupportAccessServiceGetRequestRequest]) (*connect.Response[werbotv1.SupportAccessServiceGetRequestResponse], error) {
	out, err := h.byID(ctx, req.Msg.GetId(), h.svc.Get)
	return respond(&werbotv1.SupportAccessServiceGetRequestResponse{Request: out}, err)
}

// ApproveRequest starts the access of a pending request.
func (h *Handler) ApproveRequest(ctx context.Context, req *connect.Request[werbotv1.ApproveRequestRequest]) (*connect.Response[werbotv1.ApproveRequestResponse], error) {
	out, err := h.byID(ctx, req.Msg.GetId(), h.svc.Approve)
	return respond(&werbotv1.ApproveRequestResponse{Request: out}, err)
}

// DenyRequest refuses a pending request.
func (h *Handler) DenyRequest(ctx context.Context, req *connect.Request[werbotv1.DenyRequestRequest]) (*connect.Response[werbotv1.DenyRequestResponse], error) {
	out, err := h.byID(ctx, req.Msg.GetId(), h.svc.Deny)
	return respond(&werbotv1.DenyRequestResponse{Request: out}, err)
}

// RevokeAccess ends an active access.
func (h *Handler) RevokeAccess(ctx context.Context, req *connect.Request[werbotv1.RevokeAccessRequest]) (*connect.Response[werbotv1.RevokeAccessResponse], error) {
	out, err := h.byID(ctx, req.Msg.GetId(), h.svc.Revoke)
	return respond(&werbotv1.RevokeAccessResponse{Request: out}, err)
}

// EndAccess ends the caller's own access or takes back the own pending request.
func (h *Handler) EndAccess(ctx context.Context, req *connect.Request[werbotv1.EndAccessRequest]) (*connect.Response[werbotv1.EndAccessResponse], error) {
	out, err := h.byID(ctx, req.Msg.GetId(), h.svc.End)
	return respond(&werbotv1.EndAccessResponse{Request: out}, err)
}

// byID is the answer of fn, a method of Service, about the request id.
func (h *Handler) byID(ctx context.Context, id string, fn func(context.Context, principal.Principal, uuid.UUID) (Request, error)) (*werbotv1.SupportAccessRequest, error) {
	return h.one(ctx, id, func(p principal.Principal, id uuid.UUID) (Request, error) { return fn(ctx, p, id) })
}

// one is the request that fn returns for the caller and id.
func (h *Handler) one(ctx context.Context, id string, fn func(principal.Principal, uuid.UUID) (Request, error)) (*werbotv1.SupportAccessRequest, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, err
	}
	parsed, err := rpcid.One(id)
	if err != nil {
		return nil, err
	}
	r, err := fn(p, parsed)
	if err != nil {
		return nil, err
	}
	return toProto(r, p), nil
}

func respond[T any](res *T, err error) (*connect.Response[T], error) {
	if err != nil {
		return nil, apperr.Busy(err)
	}
	return connect.NewResponse(res), nil
}

// toProto is r as p may see it. The address of the requester is for instance admins;
// the organization has the name with the login. Who decided is for the organization.
func toProto(r Request, p principal.Principal) *werbotv1.SupportAccessRequest {
	out := &werbotv1.SupportAccessRequest{Id: r.ID.String(), OrgId: r.OrgID.String(), OrgName: r.OrgName, RequestedBy: rpcid.String(r.RequestedBy),
		RequesterName: r.RequesterName, Reason: r.Reason, Ticket: r.Ticket, Role: werbotv1.Role(werbotv1.Role_value["ROLE_"+strings.ToUpper(r.Role)]), Duration: durationpb.New(r.Duration),
		Emergency: r.Emergency, Status: r.Status, ExpiresAt: timestamppb.New(r.ExpiresAt), CreatedAt: timestamppb.New(r.CreatedAt), MailFailed: r.MailFailed, MspName: r.MSPName}
	if p.InstanceAdmin {
		out.RequesterEmail = r.RequesterEmail
	}
	if p.OrgID == r.OrgID {
		out.DecidedBy = rpcid.String(r.DecidedBy)
	}
	if r.DecidedAt != nil {
		out.DecidedAt = timestamppb.New(*r.DecidedAt)
	}
	if r.StartedAt != nil {
		out.StartedAt = timestamppb.New(*r.StartedAt)
	}
	return out
}
