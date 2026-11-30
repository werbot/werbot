package gateway

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// SignTargetCert has the server sign publicKey, the ssh wire form of the
// open session sessionID's own key, for login; it returns the certificate in
// wire form. Only the public key crosses the tunnel; an answer without a
// certificate is an error.
func (c *tunnelClient) SignTargetCert(ctx context.Context, sessionID uuid.UUID, login string, publicKey []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.SignTargetCert(ctx, connect.NewRequest(&gatewayv1.SignTargetCertRequest{
		SessionId: sessionID.String(), Login: login, PublicKey: publicKey,
	}))
	if err != nil {
		return nil, err
	}
	if len(resp.Msg.GetCertificate()) == 0 {
		return nil, errors.New("sign target cert: no certificate in response")
	}
	return resp.Msg.GetCertificate(), nil
}
