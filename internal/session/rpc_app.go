package session

import (
	"context"
	"net/netip"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	idp *IdP
}

// NewAppHandler returns the handler of AppService over s and idp; acc decides
// access.
func NewAppHandler(s *Service, acc AccessChecker, idp *IdP) *AppHandler {
	return &AppHandler{s: s, acc: acc, idp: idp}
}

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

// TokenAccess decides whether p may connect to a resource from ip now, with the
// second factor of the session p calls with; a resource p may not use is
// apperr.ErrNotFound.
type TokenAccess func(ctx context.Context, p principal.Principal, resourceID uuid.UUID, ip netip.Addr) error

// AppTokenHandler serves AppService.OpenAppToken.
type AppTokenHandler struct {
	s      *Service
	access TokenAccess
}

// NewAppTokenHandler returns the handler of OpenAppToken over s; access decides
// first, so whoever may not use a resource learns nothing about it.
func NewAppTokenHandler(s *Service, access TokenAccess) *AppTokenHandler {
	return &AppTokenHandler{s: s, access: access}
}

// OpenAppToken checks the caller's access to the resource, then returns a token
// for it: to the caller only, never logged.
func (h *AppTokenHandler) OpenAppToken(ctx context.Context, req *connect.Request[werbotv1.OpenAppTokenRequest]) (*connect.Response[werbotv1.OpenAppTokenResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	id, err := uuid.Parse(req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(apperr.ErrInvalidArgument)
	}
	if err := h.access(ctx, p, id, clientip.From(ctx)); err != nil {
		return nil, apperr.ToConnect(err)
	}
	t, err := h.s.OpenAppToken(ctx, p, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.OpenAppTokenResponse{Token: t.Token, ExpiresAt: timestamppb.New(t.ExpiresAt), Url: t.URL}), nil
}

// GetSAMLIdP returns the SAML identity provider of the caller's organization.
func (h *AppHandler) GetSAMLIdP(ctx context.Context, _ *connect.Request[werbotv1.GetSAMLIdPRequest]) (*connect.Response[werbotv1.GetSAMLIdPResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	info, err := h.idp.Info(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.GetSAMLIdPResponse{EntityId: info.EntityID, SsoUrl: info.SSOURL, MetadataUrl: info.MetadataURL,
		CertPem: info.CertPEM, NextCertPem: info.NextCertPEM, CertNotAfter: timestamppb.New(info.CertNotAfter)}), nil
}

// RotateSAMLKey makes the next signing key of the caller's organization or
// puts it to use.
func (h *AppHandler) RotateSAMLKey(ctx context.Context, req *connect.Request[werbotv1.RotateSAMLKeyRequest]) (*connect.Response[werbotv1.RotateSAMLKeyResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	info, err := h.idp.RotateKey(ctx, p, req.Msg.GetPromote(), req.Msg.GetNextCertPem())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.RotateSAMLKeyResponse{EntityId: info.EntityID, SsoUrl: info.SSOURL, MetadataUrl: info.MetadataURL,
		CertPem: info.CertPEM, NextCertPem: info.NextCertPEM, CertNotAfter: timestamppb.New(info.CertNotAfter)}), nil
}

// OpenConsole signs the caller in to a cloud console. The answer carries the
// signed assertion: it is returned to the caller only, never logged.
func (h *AppHandler) OpenConsole(ctx context.Context, req *connect.Request[werbotv1.OpenConsoleRequest]) (*connect.Response[werbotv1.OpenConsoleResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	id, err := uuid.Parse(req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(apperr.ErrInvalidArgument)
	}
	t, err := h.idp.OpenConsole(ctx, p, id, req.Msg.GetInResponseTo(), req.Msg.GetRelayState())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if t.URL != "" {
		return connect.NewResponse(&werbotv1.OpenConsoleResponse{Target: &werbotv1.OpenConsoleResponse_Url{Url: t.URL}}), nil
	}
	return connect.NewResponse(&werbotv1.OpenConsoleResponse{Target: &werbotv1.OpenConsoleResponse_Post{
		Post: &werbotv1.ConsolePost{AcsUrl: t.ACSURL, SamlResponse: t.SAMLResponse, RelayState: t.RelayState}}}), nil
}
