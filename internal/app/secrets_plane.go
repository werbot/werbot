package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk/secrets"
)

var (
	// errJWTNotServed refuses a workload JWT without the AS signing key.
	errJWTNotServed = fmt.Errorf("workload jwt not served: %w", apperr.ErrUnavailable)
	// errAudienceRefused refuses a workload JWT for an audience of this server (C19).
	errAudienceRefused = fmt.Errorf("audience not allowed: %w", apperr.ErrFailedPrecondition)
)

// tunnelSecretStores serves gateways the login material of the secret
// stores offered to their pool (tunnel.SecretStores): the stored secret, a
// workload JWT signed with the AS key or a workload certificate, by the
// material of the store's method. A store outside the gateway's pool or
// organization is NotFound.
type tunnelSecretStores struct {
	c   *credential.Service
	mcp mcpCreds // the AS signing key and issuer
}

func (s tunnelSecretStores) AuthSecret(ctx context.Context, gw tunnel.Gateway, storeID uuid.UUID) (string, error) {
	return s.c.StoreAuthSecret(ctx, gw.OrgID, gw.ID, storeID)
}

// WorkloadJWT signs the workload JWT of gw's instance for a store whose
// method logs in with a JWT: credential.WorkloadClaims for vault,
// credential.PoolClaims for other kinds, for the store's audience; it
// expires at exp, WorkloadJWTTTL after iat. An audience the one rule of
// workload JWTs refuses (oauth.AudienceAllowed) gets no token.
func (s tunnelSecretStores) WorkloadJWT(ctx context.Context, gw tunnel.Gateway, storeID uuid.UUID) (string, time.Time, error) {
	if s.mcp.keys == nil {
		return "", time.Time{}, errJWTNotServed
	}
	st, err := s.c.WorkloadStore(ctx, gw.OrgID, gw.ID, storeID, secrets.MaterialJWT)
	if err != nil {
		return "", time.Time{}, err
	}
	aud := st.AuthConfig["audience"]
	if !oauth.AudienceAllowed(aud, s.mcp.issuer, s.mcp.webURL) {
		return "", time.Time{}, errAudienceRefused
	}
	now := time.Now().Truncate(time.Second)
	claims := credential.PoolClaims
	if st.Kind == "vault" {
		claims = credential.WorkloadClaims
	}
	jwt, err := s.mcp.keys.SignJWT(claims(s.mcp.issuer, gw.OrgID, gw.ID, gw.InstanceID, aud, now))
	if err != nil {
		return "", time.Time{}, err
	}
	return jwt, now.Add(credential.WorkloadJWTTTL), nil
}

// WorkloadCert signs a client certificate of gw's instance for a store
// whose method logs in with a certificate.
func (s tunnelSecretStores) WorkloadCert(ctx context.Context, gw tunnel.Gateway, storeID uuid.UUID, csrDER []byte) ([]byte, time.Time, error) {
	return s.c.IssueWorkloadCert(ctx, gw.OrgID, gw.ID, gw.InstanceID, storeID, csrDER, time.Now())
}

// poolSecretStores are the stores of orgID offered to pool poolID, by name,
// with the pool's resources referring to each; never login material.
func poolSecretStores(ctx context.Context, c *credential.Service, orgID, poolID uuid.UUID) ([]*gatewayv1.SecretStore, error) {
	stores, err := c.SnapshotStores(ctx, orgID, poolID)
	if err != nil {
		return nil, err
	}
	out := make([]*gatewayv1.SecretStore, len(stores))
	for i, st := range stores {
		kv := make(map[string]int32, len(st.KVMounts))
		for m, v := range st.KVMounts {
			kv[m] = int32(v) //nolint:gosec // 1 or 2: a domain check
		}
		ids := make([]string, len(st.ResourceIDs))
		for j, id := range st.ResourceIDs { // ascending: the canonical text sorts as the bytes
			ids[j] = id.String()
		}
		out[i] = &gatewayv1.SecretStore{Id: st.ID.String(), Name: st.Name, Kind: st.Kind, Address: st.Address,
			Namespace: st.Namespace, CaPem: st.CAPEM, KvMounts: kv, AuthMethod: st.AuthMethod, AuthConfig: st.AuthConfig,
			ResourceIds: ids}
	}
	return out, nil
}
