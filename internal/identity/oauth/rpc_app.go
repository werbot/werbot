package oauth

import (
	"context"

	"connectrpc.com/connect"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// AppClientHandler serves the OIDC client methods of AppService;
// internal/app joins it with the session part of the service.
type AppClientHandler struct{ p *Provider }

// NewAppClientHandler returns the handler of the application clients of p.
func NewAppClientHandler(p *Provider) *AppClientHandler { return &AppClientHandler{p: p} }

// GetOIDCClient returns the client of an application.
func (h *AppClientHandler) GetOIDCClient(ctx context.Context, req *connect.Request[werbotv1.GetOIDCClientRequest]) (*connect.Response[werbotv1.GetOIDCClientResponse], error) {
	pr, id, err := subjectAndID(ctx, req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	c, err := h.p.GetAppClient(ctx, pr, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.GetOIDCClientResponse{Client: h.clientMsg(c)}), nil
}

// SetOIDCClient creates or changes the client of an application; the
// response carries the secret of a new one once.
func (h *AppClientHandler) SetOIDCClient(ctx context.Context, req *connect.Request[werbotv1.SetOIDCClientRequest]) (*connect.Response[werbotv1.SetOIDCClientResponse], error) {
	pr, id, err := subjectAndID(ctx, req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	c, secret, err := h.p.SetAppClient(ctx, pr, id, req.Msg.GetRedirectUris(), req.Msg.Pkce)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.SetOIDCClientResponse{Client: h.clientMsg(c), ClientSecret: secret}), nil
}

// RotateOIDCSecret replaces the secret of the client; the response carries
// the new one once.
func (h *AppClientHandler) RotateOIDCSecret(ctx context.Context, req *connect.Request[werbotv1.RotateOIDCSecretRequest]) (*connect.Response[werbotv1.RotateOIDCSecretResponse], error) {
	pr, id, err := subjectAndID(ctx, req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	secret, err := h.p.RotateAppSecret(ctx, pr, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.RotateOIDCSecretResponse{ClientSecret: secret}), nil
}

// DeleteOIDCClient ends the client of an application.
func (h *AppClientHandler) DeleteOIDCClient(ctx context.Context, req *connect.Request[werbotv1.DeleteOIDCClientRequest]) (*connect.Response[werbotv1.DeleteOIDCClientResponse], error) {
	pr, id, err := subjectAndID(ctx, req.Msg.GetResourceId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.p.DeleteAppClient(ctx, pr, id); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DeleteOIDCClientResponse{}), nil
}

func (h *AppClientHandler) clientMsg(c AppClient) *werbotv1.OIDCClient {
	m := &werbotv1.OIDCClient{ClientId: c.ClientID, Issuer: h.p.issuer, DiscoveryUrl: h.p.issuer + oidc.DiscoveryEndpoint,
		RedirectUris: c.RedirectURIs, Pkce: c.PKCE, CreatedAt: timestamppb.New(c.CreatedAt)}
	if c.RotatedAt != nil {
		m.RotatedAt = timestamppb.New(*c.RotatedAt)
	}
	return m
}
