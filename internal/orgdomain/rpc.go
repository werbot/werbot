package orgdomain

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// Handler serves the domain methods of OrganizationService.
type Handler struct{ svc *Service }

// NewHandler returns the Connect handler of s.
func NewHandler(s *Service) *Handler { return &Handler{svc: s} }

// ListDomains lists the domains of the organization by name.
func (h *Handler) ListDomains(ctx context.Context, _ *connect.Request[werbotv1.ListDomainsRequest]) (*connect.Response[werbotv1.ListDomainsResponse], error) {
	ds, err := h.svc.List(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListDomainsResponse{}
	for _, d := range ds {
		res.Domains = append(res.Domains, toProto(d))
	}
	return connect.NewResponse(res), nil
}

// AddDomain adds a domain, not yet verified.
func (h *Handler) AddDomain(ctx context.Context, req *connect.Request[werbotv1.AddDomainRequest]) (*connect.Response[werbotv1.AddDomainResponse], error) {
	d, err := h.svc.Add(ctx, req.Msg.GetDomain())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.AddDomainResponse{Domain: toProto(d)}), nil
}

// VerifyDomain checks the TXT record of a domain.
func (h *Handler) VerifyDomain(ctx context.Context, req *connect.Request[werbotv1.VerifyDomainRequest]) (*connect.Response[werbotv1.VerifyDomainResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	d, err := h.svc.Verify(ctx, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.VerifyDomainResponse{Domain: toProto(d)}), nil
}

// DeleteDomain removes a domain.
func (h *Handler) DeleteDomain(ctx context.Context, req *connect.Request[werbotv1.DeleteDomainRequest]) (*connect.Response[werbotv1.DeleteDomainResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.svc.Delete(ctx, id); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DeleteDomainResponse{}), nil
}

func parseID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid id: %w", apperr.ErrInvalidArgument)
	}
	return id, nil
}

func toProto(d Domain) *werbotv1.OrgDomain {
	return &werbotv1.OrgDomain{Id: d.ID.String(), Domain: d.Domain, Token: d.Token, VerifiedAt: timestamp(d.VerifiedAt),
		CheckedAt: timestamp(d.CheckedAt), MissingSince: timestamp(d.MissingSince), CreatedAt: timestamppb.New(d.CreatedAt)}
}

// timestamp is t, unset for nil.
func timestamp(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}
