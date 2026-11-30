package inventory

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

func hostJoinTokenToProto(t HostJoinToken) *werbotv1.HostJoinToken {
	out := &werbotv1.HostJoinToken{Id: t.ID.String(), Name: t.Name, Labels: t.Labels, Uses: int32(t.Uses), //nolint:gosec // int32 column
		ExpiresAt: tsPtr(t.ExpiresAt), RevokedAt: tsPtr(t.RevokedAt), CreatedAt: timestamppb.New(t.CreatedAt)}
	if t.MaxUses != nil {
		out.MaxUses = int32(*t.MaxUses) //nolint:gosec // at most HostJoinTokenMaxUses
	}
	if t.CreatedBy != nil {
		out.CreatedBy = t.CreatedBy.String()
	}
	return out
}

// CreateJoinToken issues a host join token; unset expires_in takes
// JoinTokenTTLDefault, max_uses 0 sets no limit. The token is shown once.
func (r *HostRPC) CreateJoinToken(ctx context.Context, req *connect.Request[werbotv1.HostServiceCreateJoinTokenRequest]) (*connect.Response[werbotv1.HostServiceCreateJoinTokenResponse], error) {
	p, err := manager(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	m := req.Msg
	t, token, err := r.h.CreateJoinToken(ctx, p, m.GetName(), m.GetLabels(), m.GetExpiresIn().AsDuration(), int(m.GetMaxUses()))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.HostServiceCreateJoinTokenResponse{Id: t.ID.String(), Token: token, ExpiresAt: tsPtr(t.ExpiresAt)}), nil
}

// ListJoinTokens lists the host join tokens of the organization, without the tokens.
func (r *HostRPC) ListJoinTokens(ctx context.Context, _ *connect.Request[werbotv1.HostServiceListJoinTokensRequest]) (*connect.Response[werbotv1.HostServiceListJoinTokensResponse], error) {
	p, err := manager(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	ts, err := r.h.ListJoinTokens(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.HostServiceListJoinTokensResponse{Tokens: make([]*werbotv1.HostJoinToken, len(ts))}
	for i, t := range ts {
		res.Tokens[i] = hostJoinTokenToProto(t)
	}
	return connect.NewResponse(res), nil
}

// RevokeJoinToken stops a host join token.
func (r *HostRPC) RevokeJoinToken(ctx context.Context, req *connect.Request[werbotv1.HostServiceRevokeJoinTokenRequest]) (*connect.Response[werbotv1.HostServiceRevokeJoinTokenResponse], error) {
	p, err := manager(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	id, err := parseID(req.Msg.GetId())
	if err == nil {
		err = r.h.RevokeJoinToken(ctx, p, id)
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.HostServiceRevokeJoinTokenResponse{}), nil
}
