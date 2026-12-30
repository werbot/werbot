package inventory

import (
	"context"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
)

// GatewayRPC serves GatewayService and GatewayEnrollService.
type GatewayRPC struct {
	werbotv1connect.UnimplementedGatewayServiceHandler
	werbotv1connect.UnimplementedGatewayEnrollServiceHandler
	g         *Gateways
	tunnelURL string
}

// NewGatewayRPC returns the handler; tunnelURL is handed to enrolled gateways.
func NewGatewayRPC(g *Gateways, tunnelURL string) *GatewayRPC {
	return &GatewayRPC{g: g, tunnelURL: tunnelURL}
}

func tsPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func gatewayToProto(g Gateway) *werbotv1.Gateway {
	out := &werbotv1.Gateway{Id: g.ID.String(), Name: g.Name, Online: g.Online, Connectors: g.Connectors,
		CreatedAt: timestamppb.New(g.CreatedAt), SshAddress: g.SSHAddress, WsUrl: g.WSURL, HostKey: g.HostKey, Relay: g.Relay, RelayUrl: g.RelayURL, Degraded: g.Degraded, AppsDomain: g.AppsDomain, AppsCertNotAfter: tsPtr(g.AppsCertNotAfter), Instances: make([]*werbotv1.GatewayInstance, len(g.Instances))}
	for i, in := range g.Instances {
		pi := &werbotv1.GatewayInstance{Id: in.ID.String(), Hostname: in.Hostname, Version: in.Version, Connectors: in.Connectors,
			Modules: in.Modules, Online: in.Online, LastSeenAt: tsPtr(in.LastSeenAt), CertExpiresAt: timestamppb.New(in.CertExpiresAt),
			CreatedAt: timestamppb.New(in.CreatedAt), VersionStatus: string(in.VersionStatus), ActiveSessions: int32(in.Sessions)} //nolint:gosec // an int32 of the database
		if in.ClientIP.IsValid() {
			pi.ClientIp = in.ClientIP.String()
		}
		out.Instances[i] = pi
	}
	return out
}

func joinTokenToProto(t JoinToken) *werbotv1.JoinToken {
	out := &werbotv1.JoinToken{Id: t.ID.String(), MaxUses: int32(t.MaxUses), Uses: int32(t.Uses), //nolint:gosec // both come from int32 columns
		ExpiresAt: timestamppb.New(t.ExpiresAt), RevokedAt: tsPtr(t.RevokedAt), CreatedAt: timestamppb.New(t.CreatedAt)}
	if t.CreatedBy != nil {
		out.CreatedBy = t.CreatedBy.String()
	}
	return out
}

// CreateGateway adds a pool.
func (h *GatewayRPC) CreateGateway(ctx context.Context, req *connect.Request[werbotv1.CreateGatewayRequest]) (*connect.Response[werbotv1.CreateGatewayResponse], error) {
	g, err := h.g.Create(ctx, req.Msg.GetName())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.CreateGatewayResponse{Gateway: gatewayToProto(g)}), nil
}

// ListGateways lists the pools with their instances.
func (h *GatewayRPC) ListGateways(ctx context.Context, _ *connect.Request[werbotv1.ListGatewaysRequest]) (*connect.Response[werbotv1.ListGatewaysResponse], error) {
	gs, err := h.g.List(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListGatewaysResponse{Gateways: make([]*werbotv1.Gateway, len(gs))}
	for i, g := range gs {
		res.Gateways[i] = gatewayToProto(g)
	}
	return connect.NewResponse(res), nil
}

// UpdateGateway sets both addresses clients dial for a pool and, when given, the relay switch.
func (h *GatewayRPC) UpdateGateway(ctx context.Context, req *connect.Request[werbotv1.UpdateGatewayRequest]) (*connect.Response[werbotv1.UpdateGatewayResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	g, err := h.g.Update(ctx, id, req.Msg.GetSshAddress(), req.Msg.GetWsUrl(), req.Msg.Relay)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.UpdateGatewayResponse{Gateway: gatewayToProto(g)}), nil
}

// DeleteGateway removes a pool that serves no resources.
func (h *GatewayRPC) DeleteGateway(ctx context.Context, req *connect.Request[werbotv1.DeleteGatewayRequest]) (*connect.Response[werbotv1.DeleteGatewayResponse], error) {
	n, err := deleted(ctx, req.Msg.GetId(), h.g.Delete)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&werbotv1.DeleteGatewayResponse{SessionsUnconfirmed: n}), nil
}

// deleted runs remove for id and returns how many sessions had not finished.
func deleted(ctx context.Context, id string, remove func(context.Context, uuid.UUID) (int, error)) (unconfirmed int32, err error) {
	parsed, err := parseID(id)
	if err != nil {
		return 0, apperr.ToConnect(err)
	}
	n, err := remove(ctx, parsed)
	if err != nil {
		return 0, apperr.ToConnect(err)
	}
	return int32(n), nil //nolint:gosec // sessions of one pool
}

// CreateJoinToken issues a join token; unset expires_in and zero max_uses take the defaults.
func (h *GatewayRPC) CreateJoinToken(ctx context.Context, req *connect.Request[werbotv1.CreateJoinTokenRequest]) (*connect.Response[werbotv1.CreateJoinTokenResponse], error) {
	id, err := parseID(req.Msg.GetGatewayId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	tokenID, token, exp, err := h.g.CreateJoinToken(ctx, id, req.Msg.GetExpiresIn().AsDuration(), int(req.Msg.GetMaxUses()))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.CreateJoinTokenResponse{Id: tokenID.String(), Token: token, ExpiresAt: timestamppb.New(exp)}), nil
}

// ListJoinTokens lists the tokens of a pool.
func (h *GatewayRPC) ListJoinTokens(ctx context.Context, req *connect.Request[werbotv1.ListJoinTokensRequest]) (*connect.Response[werbotv1.ListJoinTokensResponse], error) {
	id, err := parseID(req.Msg.GetGatewayId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	ts, err := h.g.ListJoinTokens(ctx, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListJoinTokensResponse{Tokens: make([]*werbotv1.JoinToken, len(ts))}
	for i, t := range ts {
		res.Tokens[i] = joinTokenToProto(t)
	}
	return connect.NewResponse(res), nil
}

// RevokeJoinToken stops a token from enrolling.
func (h *GatewayRPC) RevokeJoinToken(ctx context.Context, req *connect.Request[werbotv1.RevokeJoinTokenRequest]) (*connect.Response[werbotv1.RevokeJoinTokenResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err == nil {
		err = h.g.RevokeJoinToken(ctx, id)
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.RevokeJoinTokenResponse{}), nil
}

// DeleteGatewayInstance removes one instance.
func (h *GatewayRPC) DeleteGatewayInstance(ctx context.Context, req *connect.Request[werbotv1.DeleteGatewayInstanceRequest]) (*connect.Response[werbotv1.DeleteGatewayInstanceResponse], error) {
	n, err := deleted(ctx, req.Msg.GetId(), h.g.DeleteInstance)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&werbotv1.DeleteGatewayInstanceResponse{SessionsUnconfirmed: n}), nil
}

// SetAppsDomain sets the apps domain of a pool with its wildcard certificate.
func (h *GatewayRPC) SetAppsDomain(ctx context.Context, req *connect.Request[werbotv1.SetAppsDomainRequest]) (*connect.Response[werbotv1.SetAppsDomainResponse], error) {
	m := req.Msg
	id, err := parseID(m.GetGatewayId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	g, err := h.g.SetAppsDomain(ctx, SetAppsDomainInput{GatewayID: id, Domain: m.GetDomain(), CertPEM: []byte(m.GetCertPem()), KeyPEM: []byte(m.GetKeyPem())})
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.SetAppsDomainResponse{Gateway: gatewayToProto(g)}), nil
}

// DeleteAppsCert removes the certificate of a pool and clears its apps domain.
func (h *GatewayRPC) DeleteAppsCert(ctx context.Context, req *connect.Request[werbotv1.DeleteAppsCertRequest]) (*connect.Response[werbotv1.DeleteAppsCertResponse], error) {
	id, err := parseID(req.Msg.GetGatewayId())
	if err == nil {
		err = h.g.DeleteAppsCert(ctx, id)
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DeleteAppsCertResponse{}), nil
}

// Enroll registers a gateway instance; the join token is the only credential.
func (h *GatewayRPC) Enroll(ctx context.Context, req *connect.Request[werbotv1.EnrollRequest]) (*connect.Response[werbotv1.EnrollResponse], error) {
	m := req.Msg
	en, err := h.g.Enroll(ctx, EnrollRequest{JoinToken: m.GetJoinToken(), CSRDER: m.GetCsrDer(), Hostname: m.GetHostname(),
		Version: m.GetVersion(), Connectors: m.GetConnectors(), IP: clientip.From(ctx)})
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.EnrollResponse{GatewayId: en.GatewayID.String(), InstanceId: en.InstanceID.String(),
		CertPem: string(en.CertPEM), CaPem: string(en.CAPEM), TunnelUrl: h.tunnelURL, HostKeyPem: string(en.HostKeyPEM)}), nil
}
