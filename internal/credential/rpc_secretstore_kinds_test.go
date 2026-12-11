package credential_test

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestListSecretStoreKinds(t *testing.T) {
	e := storeSetup(t)
	h := credential.NewSecretStoreHandler(e.svc)
	res, err := h.ListSecretStoreKinds(e.ctx, connect.NewRequest(&werbotv1.ListSecretStoreKindsRequest{}))
	require.NoError(t, err)
	byKind := map[string]*werbotv1.SecretStoreKind{}
	var kinds []string
	for _, k := range res.Msg.GetKinds() {
		byKind[k.GetKind()] = k
		kinds = append(kinds, k.GetKind())
	}
	assert.Equal(t, []string{"fake_sm", "rewrite_sm", "vault"}, kinds, "every described kind of the binary, by kind")
	assert.True(t, proto.Equal(&werbotv1.SecretStoreKind{Kind: "vault", Scheme: "vault", AuthMethods: []*werbotv1.SecretStoreAuthMethod{
		{Name: "approle", Material: "secret"}, {Name: "jwt", Material: "jwt"},
		{Name: "kubernetes", Material: "sa_token"}, {Name: "token", Material: "secret"},
	}}, byKind["vault"]), "vault %v", byKind["vault"])
	assert.True(t, proto.Equal(&werbotv1.SecretStoreKind{Kind: "fake_sm", Scheme: "fake", Feature: "cloud_secrets",
		AuthMethods: []*werbotv1.SecretStoreAuthMethod{{Name: "cert", Material: "cert"}, {Name: "key", Material: "secret"},
			{Name: "oidc", Material: "jwt"}, {Name: "password", Material: "secret"}}}, byKind["fake_sm"]), "fake %v", byKind["fake_sm"])

	member := principal.With(context.Background(), e.f.Principal(e.f.MemberID))
	_, err = h.ListSecretStoreKinds(member, connect.NewRequest(&werbotv1.ListSecretStoreKindsRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = h.ListSecretStoreKinds(context.Background(), connect.NewRequest(&werbotv1.ListSecretStoreKindsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

func identity(ctx context.Context, t *testing.T, h *credential.SecretStoreHandler) (*werbotv1.GetWorkloadIdentityResponse, error) {
	t.Helper()
	res, err := h.GetWorkloadIdentity(ctx, connect.NewRequest(&werbotv1.GetWorkloadIdentityRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func TestGetWorkloadIdentity(t *testing.T) {
	e := storeSetup(t)
	e.svc.WorkloadIssuer = "https://werbot.example"
	h := credential.NewSecretStoreHandler(e.svc)
	got, err := identity(e.ctx, t, h)
	require.NoError(t, err)
	b, _ := pem.Decode([]byte(got.GetCaPem()))
	require.NotNil(t, b)
	ca, err := x509.ParseCertificate(b.Bytes)
	require.NoError(t, err)
	assert.True(t, ca.IsCA)
	assert.Equal(t, "https://werbot.example", got.GetIssuer())
	assert.Equal(t, "https://werbot.example/oauth/keys", got.GetJwksUri())
	again, err := identity(e.ctx, t, h)
	require.NoError(t, err)
	assert.Equal(t, got.GetCaPem(), again.GetCaPem())

	_, err = identity(principal.With(context.Background(), e.f.Principal(e.f.MemberID)), t, h)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = identity(context.Background(), t, h)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

// Without the AS key the server signs no workload JWT: the CA is served,
// issuer and jwks_uri are empty (G3).
func TestGetWorkloadIdentityNoKey(t *testing.T) {
	e := storeSetup(t)
	got, err := identity(e.ctx, t, credential.NewSecretStoreHandler(e.svc))
	require.NoError(t, err)
	assert.NotEmpty(t, got.GetCaPem())
	assert.Empty(t, got.GetIssuer())
	assert.Empty(t, got.GetJwksUri())
}

func TestCreateSecretStoreKindRPC(t *testing.T) {
	e := storeSetup(t)
	h := credential.NewSecretStoreHandler(e.svc)
	req := func(kind string) *connect.Request[werbotv1.CreateSecretStoreRequest] {
		return connect.NewRequest(&werbotv1.CreateSecretStoreRequest{Kind: kind, Name: "main", Address: "https://fake.example",
			AuthMethod: "cert", PoolIds: []string{e.f.GatewayID.String()}})
	}
	for _, c := range []struct {
		grant      bool
		configure  bool
		code       connect.Code
		text, name string
	}{
		{false, false, connect.CodePermissionDenied, "feature not licensed", "no grant"},
		{true, false, connect.CodeFailedPrecondition, "license expired", "expired"},
	} {
		e.svc.License = grant(c.grant, c.configure)
		_, err := h.CreateSecretStore(e.ctx, req("fake_sm"))
		assert.Equal(t, c.code, connect.CodeOf(err), c.name)
		assert.ErrorContains(t, err, c.text, c.name)
	}
	e.svc.License = grant(true, true)
	_, err := h.CreateSecretStore(e.ctx, req("x"))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "unknown secret store kind")
	res, err := h.CreateSecretStore(e.ctx, req("fake_sm"))
	require.NoError(t, err)
	assert.Equal(t, "fake_sm", res.Msg.GetStore().GetKind())
	assert.Equal(t, map[string]string{"audience": "fake-aud"}, res.Msg.GetStore().GetAuthConfig())
}
