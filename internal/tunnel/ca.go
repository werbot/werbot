package tunnel

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// TargetCerts signs the gateway's per-session keys for ssh_ca targets;
// *identity.Service implements it.
type TargetCerts interface {
	// SignTargetCert signs pub for login, for the open session sessionID of
	// instanceID in orgID (else apperr.ErrNotFound); the resource must use
	// ssh_ca credentials and login must be the one it expects.
	SignTargetCert(ctx context.Context, orgID, instanceID, sessionID uuid.UUID, login string, pub gossh.PublicKey) (*gossh.Certificate, error)
}

// SignTargetCert signs the public key of a session of the caller's instance
// for the target login and answers the certificate in ssh wire form. Only
// the public key crosses the tunnel; the signer checks the session.
func (h *Handler) SignTargetCert(ctx context.Context, req *connect.Request[gatewayv1.SignTargetCertRequest]) (*connect.Response[gatewayv1.SignTargetCertResponse], error) {
	g, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if h.d.TargetCerts == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("target certificates are not served"))
	}
	sessionID, err := parseID(req.Msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, err
	}
	pub, err := gossh.ParsePublicKey(req.Msg.GetPublicKey())
	if err != nil {
		return nil, invalid("public_key")
	}
	cert, err := h.d.TargetCerts.SignTargetCert(ctx, g.OrgID, g.InstanceID, sessionID, req.Msg.GetLogin(), pub)
	if err != nil {
		return nil, h.fail(ctx, "sign target cert", err)
	}
	return connect.NewResponse(&gatewayv1.SignTargetCertResponse{Certificate: cert.Marshal()}), nil
}
