package credential_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// TestStoreMaterialRules: a gateway gets a stored secret or a store for a
// workload identity only when the method's material matches.
func TestStoreMaterialRules(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	ctx, org, pool := context.Background(), e.f.OrgID, e.f.GatewayID
	key, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("key", "key"))
	require.NoError(t, err)
	oidc, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("oidc", "oidc"))
	require.NoError(t, err)
	cert, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("cert", "cert"))
	require.NoError(t, err)

	secret, err := e.svc.StoreAuthSecret(ctx, org, pool, key.ID)
	require.NoError(t, err)
	if secret != authMarker {
		t.Fatal("a key store gives back another secret")
	}
	st, err := e.svc.WorkloadStore(ctx, org, pool, oidc.ID, secrets.MaterialJWT)
	require.NoError(t, err)
	assert.Equal(t, oidc.Store, st)
	assert.Equal(t, "fake-aud", st.AuthConfig["audience"])
	st, err = e.svc.WorkloadStore(ctx, org, pool, cert.ID, secrets.MaterialCert)
	require.NoError(t, err)
	assert.Equal(t, cert.Store, st)

	orgB := dbtest.Org(t, e.pool)
	for name, c := range map[string]struct {
		org, pool, store uuid.UUID
		m                secrets.Material
		want             error
	}{
		"cert as jwt":      {org, pool, cert.ID, secrets.MaterialJWT, apperr.ErrFailedPrecondition},
		"jwt as cert":      {org, pool, oidc.ID, secrets.MaterialCert, apperr.ErrFailedPrecondition},
		"key as jwt":       {org, pool, key.ID, secrets.MaterialJWT, apperr.ErrFailedPrecondition},
		"pool not offered": {org, e.f.OtherGatewayID, oidc.ID, secrets.MaterialJWT, apperr.ErrNotFound},
		"other org":        {orgB, pool, oidc.ID, secrets.MaterialJWT, apperr.ErrNotFound},
	} {
		got, err := e.svc.WorkloadStore(ctx, c.org, c.pool, c.store, c.m)
		assert.ErrorIs(t, err, c.want, name)
		assert.Zero(t, got, name)
	}
	for name, id := range map[string]uuid.UUID{"cert": cert.ID, "oidc": oidc.ID} {
		secret, err := e.svc.StoreAuthSecret(ctx, org, pool, id)
		assert.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
		assert.Empty(t, secret, name)
	}
}

func TestPoolClaims(t *testing.T) {
	org, pool, inst := uuid.New(), uuid.New(), uuid.New()
	now := time.Unix(1_800_000_000, 0)
	c := credential.PoolClaims("https://werbot.example", org, pool, inst, "fake-aud", now)
	assert.Equal(t, "https://werbot.example", c["iss"])
	assert.Equal(t, "gateway:"+pool.String(), c["sub"])
	assert.Equal(t, "fake-aud", c["aud"])
	assert.Equal(t, pool.String(), c["werbot_pool"])
	assert.Equal(t, org.String(), c["werbot_org"])
	assert.Equal(t, inst.String(), c["werbot_instance"])
	assert.Equal(t, now.Unix(), c["iat"])
	assert.Equal(t, now.Unix()+300, c["exp"])
	jti, err := uuid.Parse(c["jti"].(string))
	require.NoError(t, err)
	assert.Equal(t, uuid.Version(7), jti.Version())
	assert.NotEqual(t, c["jti"], credential.PoolClaims("i", org, pool, inst, "a", now)["jti"])
	assert.Len(t, c, 9)
}

// TestWorkloadSubjectNotConfigurable: no store sets the subject of the
// gateway's workload identity (G10).
func TestWorkloadSubjectNotConfigurable(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	for _, k := range []string{"sub", "subject"} {
		for _, method := range []string{"cert", "key", "oidc"} {
			in := e.fake("fake", method)
			in.AuthConfig = map[string]string{k: "gateway:x"}
			_, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
			assert.ErrorIs(t, err, apperr.ErrInvalidArgument, k+" "+method)
		}
		in := e.jwt("vlt")
		in.AuthConfig[k] = "gateway:x"
		_, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, k+" vault")
	}
	assert.Zero(t, e.count(t, "SELECT count(*) FROM secret_store"))
	s, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("fake", "oidc"))
	require.NoError(t, err, "control: the same store without a subject")
	in := e.fake("fake", "oidc")
	in.AuthConfig = map[string]string{"subject": "gateway:x"}
	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, in)
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)
}

// TestStoreMaterialLicense: a gateway gets no login material for a store of
// a licensed kind without an enforced grant; an expired grant keeps working
// (C17) and vault needs none.
func TestStoreMaterialLicense(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	ctx, org, pool := context.Background(), e.f.OrgID, e.f.GatewayID
	key, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("key", "key"))
	require.NoError(t, err)
	oidc, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("oidc", "oidc"))
	require.NoError(t, err)
	cert, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("cert", "cert"))
	require.NoError(t, err)
	vlt, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	req := csr(t, p256)
	use := func() []error {
		_, err1 := e.svc.StoreAuthSecret(ctx, org, pool, key.ID)
		_, err2 := e.svc.WorkloadStore(ctx, org, pool, oidc.ID, secrets.MaterialJWT)
		_, _, err3 := e.svc.IssueWorkloadCert(ctx, org, pool, uuid.New(), cert.ID, req, time.Now())
		return []error{err1, err2, err3}
	}
	for name, g := range map[string]func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant{"granted": grant(true, true), "expired": grant(true, false)} {
		e.svc.License = g
		for i, err := range use() {
			assert.NoError(t, err, "%s %d", name, i)
		}
	}
	for name, g := range map[string]func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant{"no license": nil, "not enforced": grant(false, false)} {
		e.svc.License = g
		for i, err := range use() {
			assert.ErrorIs(t, err, credential.ErrNotLicensed, "%s %d", name, i)
		}
		_, err := e.svc.StoreAuthSecret(ctx, org, pool, vlt.ID)
		assert.NoError(t, err, name+": vault needs no license")
	}
}
