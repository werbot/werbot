package inventory

import (
	"bytes"
	"context"

	"connectrpc.com/connect"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// HostRPC serves HostService. Enroll, BeginRenew and Renew are public: the
// join token and the host key are their credentials. The rest is for
// owners and admins.
type HostRPC struct {
	werbotv1connect.UnimplementedHostServiceHandler
	h *Hosts
}

// NewHostRPC returns the HostService handler.
func NewHostRPC(h *Hosts) *HostRPC { return &HostRPC{h: h} }

// manager is the caller when it may manage gateways and hosts: an owner or admin.
func manager(ctx context.Context) (principal.Principal, error) {
	return principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
}

// parseHostKey reads exactly one key from an authorized_keys line.
func parseHostKey(line string) (ssh.PublicKey, error) {
	key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(bytes.TrimSpace(rest)) > 0 {
		return nil, invalid("host key must be one authorized_keys line")
	}
	return key, nil
}

func enrollInput(ctx context.Context, m *werbotv1.HostServiceEnrollRequest) (EnrollInput, error) {
	if len(m.GetHostKeys()) != 1 {
		return EnrollInput{}, invalid("host key must be one ssh-ed25519 key")
	}
	key, err := parseHostKey(m.GetHostKeys()[0])
	if err != nil {
		return EnrollInput{}, err
	}
	in := EnrollInput{Token: m.GetToken(), Hostname: m.GetHostname(), Principals: m.GetPrincipals(), HostKey: key,
		Signature: m.GetSignature(), IP: clientip.From(ctx)}
	if r := m.GetRegister(); r != nil {
		pool, err := parseGatewayID(r.GetPoolId())
		if err != nil {
			return EnrollInput{}, err
		}
		in.Register = &RegisterInput{Name: r.GetName(), Login: r.GetLogin(), Labels: r.GetLabels(), PoolID: pool}
	}
	return in, nil
}

// Enroll signs the host key of a host holding a join token.
func (r *HostRPC) Enroll(ctx context.Context, req *connect.Request[werbotv1.HostServiceEnrollRequest]) (*connect.Response[werbotv1.HostServiceEnrollResponse], error) {
	in, err := enrollInput(ctx, req.Msg)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	en, err := r.h.Enroll(ctx, in)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.HostServiceEnrollResponse{HostId: en.HostID.String(), HostCertificates: []string{sshca.AuthorizedKey(en.Certificate)},
		TargetCaKeys: en.TargetCAKeys, HostCaKeys: en.HostCAKeys}
	if en.ResourceID != nil {
		res.ResourceId = en.ResourceID.String()
	}
	return connect.NewResponse(res), nil
}

// BeginRenew hands a host a renewal nonce.
func (r *HostRPC) BeginRenew(ctx context.Context, req *connect.Request[werbotv1.HostServiceBeginRenewRequest]) (*connect.Response[werbotv1.HostServiceBeginRenewResponse], error) {
	id, err := parseID(req.Msg.GetHostId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	nonce, err := r.h.BeginRenew(ctx, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.HostServiceBeginRenewResponse{Nonce: nonce}), nil
}

// Renew renews a host certificate against the host key's signature of the nonce.
func (r *HostRPC) Renew(ctx context.Context, req *connect.Request[werbotv1.HostServiceRenewRequest]) (*connect.Response[werbotv1.HostServiceRenewResponse], error) {
	m := req.Msg
	id, err := parseID(m.GetHostId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	key, err := parseHostKey(m.GetHostKey())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	rn, err := r.h.Renew(ctx, id, m.GetNonce(), m.GetSignature(), key)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.HostServiceRenewResponse{HostCertificates: []string{sshca.AuthorizedKey(rn.Certificate)},
		TargetCaKeys: rn.TargetCAKeys, HostCaKeys: rn.HostCAKeys}), nil
}

func hostToProto(h Host) *werbotv1.Host {
	out := &werbotv1.Host{Id: h.ID.String(), Hostname: h.Hostname, Principals: h.Principals, HostKeyFingerprint: h.HostKeyFingerprint,
		CertSerial: h.CertSerial, CertExpiresAt: timestamppb.New(h.CertExpiresAt), CaGeneration: int32(h.CAGeneration), //nolint:gosec // small generation
		LastRenewedAt: timestamppb.New(h.LastRenewedAt), RevokedAt: tsPtr(h.RevokedAt), EnrolledAt: timestamppb.New(h.EnrolledAt),
		RenewPending: h.RenewPending}
	if h.ResourceID != nil {
		out.ResourceId = h.ResourceID.String()
	}
	return out
}

// ListHosts lists the hosts of the organization.
func (r *HostRPC) ListHosts(ctx context.Context, _ *connect.Request[werbotv1.HostServiceListHostsRequest]) (*connect.Response[werbotv1.HostServiceListHostsResponse], error) {
	p, err := manager(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	hs, err := r.h.List(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.HostServiceListHostsResponse{Hosts: make([]*werbotv1.Host, len(hs))}
	for i, h := range hs {
		res.Hosts[i] = hostToProto(h)
	}
	return connect.NewResponse(res), nil
}

// RevokeHost revokes every certificate of a host.
func (r *HostRPC) RevokeHost(ctx context.Context, req *connect.Request[werbotv1.HostServiceRevokeHostRequest]) (*connect.Response[werbotv1.HostServiceRevokeHostResponse], error) {
	p, err := manager(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	id, err := parseID(req.Msg.GetId())
	if err == nil {
		err = r.h.Revoke(ctx, p, id)
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.HostServiceRevokeHostResponse{}), nil
}
