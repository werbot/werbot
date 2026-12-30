package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// appKind is the licensed kind "fake_sm" of the app tests: oidc logs in
// with a workload JWT, cert with a workload certificate; no defaults.
type appKind struct{}

func init() { secrets.Register(appKind{}) }

func (appKind) Kind() string         { return "fake_sm" }
func (appKind) Scheme() string       { return "fake" }
func (appKind) Feature() sdk.Feature { return sdk.FeatureCloudSecrets }

func (appKind) AuthMethods() map[string]secrets.Material {
	return map[string]secrets.Material{"oidc": secrets.MaterialJWT, "cert": secrets.MaterialCert}
}

func (appKind) ValidateStore(s secrets.Store) (secrets.Store, error) { return s, nil }

func (appKind) ValidateRef(secrets.Store, secrets.Ref) error { return nil }

func (appKind) Fetch(context.Context, secrets.Store, secrets.Ref, secrets.Auth) ([]byte, error) {
	return nil, secrets.ErrUnavailable
}

// kindStore creates a licensed fake_sm store name with method and audience
// aud ("" for none) offered to pools.
func (s mcpStage) kindStore(t *testing.T, name, method, aud string, pools ...uuid.UUID) uuid.UUID {
	t.Helper()
	s.stage4.d.Credential.License = func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant {
		return sdk.Grant{Enforce: true, Configure: true}
	}
	in := credential.SecretStoreInput{Kind: "fake_sm", Name: name, Address: "https://fake.example", AuthMethod: method, PoolIDs: pools}
	if aud != "" {
		in.AuthConfig = map[string]string{"audience": aud}
	}
	st, err := s.stage4.d.Credential.CreateSecretStore(context.Background(), s.f.Principal(s.f.OwnerID), in)
	require.NoError(t, err)
	return st.ID
}

// A workload JWT names the pool as sub for other kinds, with the instance
// as a claim of its own; vault keeps the P3 subject.
func TestIssueWorkloadJWTSubjectByKind(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	g := gwOf(s.f.OrgID, s.f.GatewayID, s.f.InstanceID)
	jwt, _, err := s.d.SecretStores.WorkloadJWT(ctx, g, s.kindStore(t, "fake", "oidc", "fake-aud", s.f.GatewayID))
	require.NoError(t, err)
	c, err := (&assertionCheck{keys: s.keys, issuer: testIssuer, audience: "fake-aud"}).verify(jwt)
	require.NoError(t, err)
	assert.Equal(t, "gateway:"+s.f.GatewayID.String(), c["sub"])
	assert.Equal(t, s.f.InstanceID.String(), c["werbot_instance"])
	assert.Equal(t, s.f.GatewayID.String(), c["werbot_pool"])
	assert.Equal(t, s.f.OrgID.String(), c["werbot_org"])

	jwt, _, err = s.d.SecretStores.WorkloadJWT(ctx, g, s.storeOf(t, "main", "jwt", s.f.GatewayID))
	require.NoError(t, err)
	c, err = (&assertionCheck{keys: s.keys, issuer: testIssuer, audience: "openbao"}).verify(jwt)
	require.NoError(t, err)
	assert.Equal(t, "gateway:"+s.f.GatewayID.String()+"/"+s.f.InstanceID.String(), c["sub"])
	assert.NotContains(t, c, "werbot_instance")
}

// The server signs no workload JWT for the empty audience, the Werbot API
// or an audience equal to or under its own URLs (public and web), for every
// kind (C19).
func TestIssueWorkloadJWTAudienceRefused(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	g := gwOf(s.f.OrgID, s.f.GatewayID, s.f.InstanceID)
	const webURL = "https://ui.werbot.test"
	ts := tunnelSecretStores{c: s.stage4.d.Credential, mcp: s.stage4.d.MCP}
	ts.mcp.webURL = webURL
	_, _, err := ts.WorkloadJWT(ctx, g, s.kindStore(t, "ok", "oidc", "fake-aud", s.f.GatewayID))
	require.NoError(t, err, "control: another audience")
	stores := map[string]uuid.UUID{"none": s.kindStore(t, "none", "oidc", "", s.f.GatewayID)}
	for i, aud := range []string{"werbot-api", testIssuer, testIssuer + "/x", strings.ToUpper(testIssuer) + "/", webURL, webURL + "/app"} {
		stores[aud] = s.kindStore(t, "aud-"+string(rune('a'+i)), "oidc", aud, s.f.GatewayID)
	}
	vault := credential.SecretStoreInput{Name: "vlt", Address: "https://vault.example", AuthMethod: "jwt",
		AuthConfig: map[string]string{"role": "werbot", "audience": "werbot-api"}, PoolIDs: []uuid.UUID{s.f.GatewayID}}
	st, err := s.stage4.d.Credential.CreateSecretStore(ctx, s.f.Principal(s.f.OwnerID), vault)
	require.NoError(t, err)
	stores["vault werbot-api"] = st.ID
	for name, id := range stores {
		jwt, _, err := ts.WorkloadJWT(ctx, g, id)
		assert.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
		assert.ErrorContains(t, err, "audience not allowed", name)
		assert.Empty(t, jwt, name)
	}
}

// csrOf is a CSR of key.
func csrOf(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	require.NoError(t, err)
	return der
}

// A gateway instance gets a client certificate of its pool for a cert
// store; another key type and another material are refused.
func TestIssueWorkloadCertRPC(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	g := gwOf(s.f.OrgID, s.f.GatewayID, s.f.InstanceID)
	store := s.kindStore(t, "cert", "cert", "", s.f.GatewayID)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	certPEM, exp, err := s.d.SecretStores.WorkloadCert(ctx, g, store, csrOf(t, key))
	require.NoError(t, err)
	b, _ := pem.Decode(certPEM)
	require.NotNil(t, b)
	leaf, err := x509.ParseCertificate(b.Bytes)
	require.NoError(t, err)
	assert.True(t, leaf.NotAfter.Equal(exp))
	assert.Equal(t, "gateway:"+s.f.GatewayID.String(), leaf.Subject.CommonName)
	assert.Equal(t, []string{s.f.InstanceID.String()}, leaf.Subject.OrganizationalUnit)

	_, ed, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, _, err = s.d.SecretStores.WorkloadCert(ctx, g, store, csrOf(t, ed))
	assert.ErrorIs(t, err, credential.ErrWorkloadKey)
	_, _, err = s.d.SecretStores.WorkloadCert(ctx, g, s.kindStore(t, "oidc", "oidc", "fake-aud", s.f.GatewayID), csrOf(t, key))
	assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
}

// A pool outside pool_ids and another organization's instance get NotFound.
func TestIssueWorkloadCertForeignPoolDenied(t *testing.T) {
	s := newMCPStage(t)
	ctx := context.Background()
	store := s.kindStore(t, "cert", "cert", "", s.f.GatewayID)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	foreignOrg := dbtest.Org(t, s.pool)
	for _, g := range []tunnel.Gateway{gwOf(s.f.OrgID, s.f.OtherGatewayID, s.f.OtherInstanceID),
		gwOf(foreignOrg, dbtest.Gateway(t, s.pool, foreignOrg, "edge"), uuid.New())} {
		cert, _, err := s.d.SecretStores.WorkloadCert(ctx, g, store, csrOf(t, key))
		assert.ErrorIs(t, err, apperr.ErrNotFound)
		assert.Nil(t, cert)
	}
}

// Served, the owner reads the kinds and the workload identity with the
// server's issuer; a run token is refused (G6).
func TestGetWorkloadIdentityServed(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	stores := werbotv1connect.NewSecretStoreServiceClient(r.web, r.base)
	got, err := stores.GetWorkloadIdentity(ctx, connect.NewRequest(&werbotv1.GetWorkloadIdentityRequest{}))
	require.NoError(t, err)
	assert.NotEmpty(t, got.Msg.GetCaPem())
	require.NotEmpty(t, got.Msg.GetIssuer(), "the server signs workload JWTs")
	assert.Equal(t, got.Msg.GetIssuer()+"/oauth/keys", got.Msg.GetJwksUri())
	kinds, err := stores.ListSecretStoreKinds(ctx, connect.NewRequest(&werbotv1.ListSecretStoreKindsRequest{}))
	require.NoError(t, err)
	assert.NotEmpty(t, kinds.Msg.GetKinds())

	api := werbotv1connect.NewSecretStoreServiceClient(http.DefaultClient, r.base)
	run := r.runToken(t, "claude")
	_, err = api.GetWorkloadIdentity(ctx, withBearer(&werbotv1.GetWorkloadIdentityRequest{}, run))
	assertDenied(t, err, "not allowed for agent tokens", "GetWorkloadIdentity")
	_, err = api.ListSecretStoreKinds(ctx, withBearer(&werbotv1.ListSecretStoreKindsRequest{}, run))
	assertDenied(t, err, "not allowed for agent tokens", "ListSecretStoreKinds")
	_, err = api.GetWorkloadIdentity(ctx, withBearer(&werbotv1.GetWorkloadIdentityRequest{}, r.token))
	require.NoError(t, err, "the owner's CLI token")
}

// Without the AS key no workload JWT is signed, so no issuer is served.
func TestWorkloadIssuerNeedsKey(t *testing.T) {
	assert.Empty(t, mcpCreds{issuer: testIssuer}.workloadIssuer())
}
