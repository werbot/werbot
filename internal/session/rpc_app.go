package session

import (
	"context"
	"net/netip"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
)

// AccessChecker decides whether userID may connect to a resource from ip;
// a refusal is apperr.ErrNotFound, so a resource the user may not use does
// not show.
type AccessChecker interface {
	CheckConnect(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr) error
}

// AppHandler serves AppService.
type AppHandler struct {
	werbotv1connect.UnimplementedAppServiceHandler
	s   *Service
	acc AccessChecker
}

// NewAppHandler returns the handler of AppService over s; acc decides access.
func NewAppHandler(s *Service, acc AccessChecker) *AppHandler { return &AppHandler{s: s, acc: acc} }

// OpenApp checks the caller's access to the application, then returns its
// login URL or callback URL. The URL carries a login code: it is returned
// to the caller only, never logged.
func (h *AppHandler) OpenApp(ctx context.Context, req *connect.Request[werbotv1.OpenAppRequest]) (*connect.Response[werbotv1.OpenAppResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	id, err := uuid.Parse(req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(apperr.ErrInvalidArgument)
	}
	if err := h.acc.CheckConnect(ctx, p.OrgID, p.UserID, id, clientip.From(ctx)); err != nil {
		return nil, apperr.ToConnect(err)
	}
	link, err := h.s.OpenApp(ctx, p, OpenAppInput{ResourceID: id, Next: req.Msg.GetNext(), State: req.Msg.GetState()})
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.OpenAppResponse{Url: link}), nil
}
