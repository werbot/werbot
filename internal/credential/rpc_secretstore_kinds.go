package credential

import (
	"context"
	"slices"
	"strings"

	"connectrpc.com/connect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk/secrets"
)

// jwksPath is the JWKS route of the AS (/oauth/keys).
const jwksPath = "/oauth/keys"

// ListSecretStoreKinds returns the store kinds of this binary, by kind, each
// with its login methods by name; the UI hides kinds whose feature is not
// licensed.
func (h *SecretStoreHandler) ListSecretStoreKinds(ctx context.Context, _ *connect.Request[werbotv1.ListSecretStoreKindsRequest]) (*connect.Response[werbotv1.ListSecretStoreKindsResponse], error) {
	if _, err := storeManager(ctx); err != nil {
		return nil, err
	}
	res := &werbotv1.ListSecretStoreKindsResponse{}
	for _, p := range secrets.Kinds() {
		d := p.(secrets.Describer) // Kinds returns describers only
		k := &werbotv1.SecretStoreKind{Kind: p.Kind(), Scheme: d.Scheme(), Feature: string(d.Feature())}
		for name, m := range d.AuthMethods() {
			k.AuthMethods = append(k.AuthMethods, &werbotv1.SecretStoreAuthMethod{Name: name, Material: string(m)})
		}
		slices.SortFunc(k.AuthMethods, func(a, b *werbotv1.SecretStoreAuthMethod) int { return strings.Compare(a.GetName(), b.GetName()) })
		res.Kinds = append(res.Kinds, k)
	}
	return connect.NewResponse(res), nil
}

// GetWorkloadIdentity returns the organization's workload CA (created on
// first use) and, while the server signs workload JWTs, their issuer and
// JWKS URL; without the AS key both are "".
func (h *SecretStoreHandler) GetWorkloadIdentity(ctx context.Context, _ *connect.Request[werbotv1.GetWorkloadIdentityRequest]) (*connect.Response[werbotv1.GetWorkloadIdentityResponse], error) {
	p, err := storeManager(ctx)
	if err != nil {
		return nil, err
	}
	ca, err := h.s.WorkloadCA(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.GetWorkloadIdentityResponse{CaPem: string(ca), Issuer: h.s.WorkloadIssuer}
	if res.Issuer != "" {
		res.JwksUri = res.Issuer + jwksPath
	}
	return connect.NewResponse(res), nil
}
