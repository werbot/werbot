package gateway

import (
	"context"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// secretOf is the Secret of a credential the server handed out: its value,
// or its reference for the pipeline to resolve. nil is no credential.
func secretOf(c *gatewayv1.Credential) Secret {
	return Secret{Kind: c.GetKind(), Value: c.GetValue(), Username: c.GetUsername(), ref: c.GetRef()}
}

// IssueWorkloadJWT asks for a workload JWT of this gateway for jwt store
// storeID. The JWT is login material: never log it.
func (c *tunnelClient) IssueWorkloadJWT(ctx context.Context, storeID uuid.UUID) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.IssueWorkloadJWT(ctx, connect.NewRequest(&gatewayv1.IssueWorkloadJWTRequest{StoreId: storeID.String()}))
	if err != nil {
		return "", time.Time{}, err
	}
	return resp.Msg.GetJwt(), resp.Msg.GetExpiresAt().AsTime(), nil
}

// GetSecretStoreAuth asks for the stored login secret (secret_id or token)
// of approle or token store storeID. It is login material: never log it.
func (c *tunnelClient) GetSecretStoreAuth(ctx context.Context, storeID uuid.UUID) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.GetSecretStoreAuth(ctx, connect.NewRequest(&gatewayv1.GetSecretStoreAuthRequest{StoreId: storeID.String()}))
	if err != nil {
		return "", err
	}
	return resp.Msg.GetSecret(), nil
}

// IssueWorkloadCert asks for a client certificate of this gateway for cert
// store storeID, signing the key of csrDER. The key never leaves the gateway.
func (c *tunnelClient) IssueWorkloadCert(ctx context.Context, storeID uuid.UUID, csrDER []byte) ([]byte, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.IssueWorkloadCert(ctx, connect.NewRequest(&gatewayv1.IssueWorkloadCertRequest{StoreId: storeID.String(), CsrDer: csrDER}))
	if err != nil {
		return nil, time.Time{}, err
	}
	return resp.Msg.GetCertPem(), resp.Msg.GetExpiresAt().AsTime(), nil
}
