package credential_test

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk/secrets"
)

// inPool inserts a resource of the fixture org served by gatewayID.
func (e storeEnv) inPool(t *testing.T, name string, gatewayID uuid.UUID) uuid.UUID {
	t.Helper()
	id := dbtest.Resource(t, e.pool, e.f.OrgID, name, nil)
	_, err := e.pool.Exec(context.Background(), "UPDATE resource SET gateway_id = $1 WHERE id = $2", gatewayID, id)
	require.NoError(t, err)
	return id
}

func TestSnapshotStores(t *testing.T) {
	e := storeSetup(t)
	p1, p2 := e.f.GatewayID, e.f.OtherGatewayID
	a := e.jwt("main")
	a.KVMounts = map[string]int{"kv": 1}
	a.AuthConfig = map[string]string{"role": "r", "audience": "openbao"}
	storeA, err := e.svc.CreateSecretStore(e.ctx, e.p, a)
	require.NoError(t, err)
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("main-2"))
	require.NoError(t, err)
	b := e.jwt("other")
	b.PoolIDs = []uuid.UUID{p2}
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, b)
	require.NoError(t, err)
	dbtest.SecretStore(t, e.pool, dbtest.Org(t, e.pool), "foreign", p1)

	var want []uuid.UUID
	for _, name := range []string{"r3", "r1", "r2"} {
		res := e.inPool(t, name, p1)
		require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, "vault://main/kv/"+name+"#k"))
		want = append(want, res)
	}
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, want[0], credential.SlotAgentReadonly, connector.CredentialPassword, "vault://main/kv/x#k"))
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, "vault://main-2/kv/a#k"))
	inP2 := e.inPool(t, "p2", p2)
	_, err = e.pool.Exec(context.Background(),
		"INSERT INTO credential (org_id, resource_id, kind, ref, slot) VALUES ($1, $2, 'password', 'vault://main/kv/a#k', 'primary')", e.f.OrgID, inP2)
	require.NoError(t, err)
	slices.SortFunc(want, func(x, y uuid.UUID) int { return bytes.Compare(x[:], y[:]) })

	got, err := e.svc.SnapshotStores(context.Background(), e.f.OrgID, p1)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, credential.SnapshotStore{Store: storeA.Store, ResourceIDs: want}, got[0])
	assert.Equal(t, "main-2", got[1].Name)
	assert.Equal(t, []uuid.UUID{e.f.ResourceID}, got[1].ResourceIDs)

	got, err = e.svc.SnapshotStores(context.Background(), e.f.OrgID, p2)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "other", got[0].Name)
	assert.Empty(t, got[0].ResourceIDs, "a ref of a p2 resource to a store of p1 only is not listed")
}

// TestSnapshotStoresEmptyPools: a store with no pools is given to no pool.
func TestSnapshotStoresEmptyPools(t *testing.T) {
	e := storeSetup(t)
	dbtest.SecretStore(t, e.pool, e.f.OrgID, "lonely")
	for _, pool := range []uuid.UUID{e.f.GatewayID, e.f.OtherGatewayID} {
		got, err := e.svc.SnapshotStores(context.Background(), e.f.OrgID, pool)
		require.NoError(t, err)
		assert.Empty(t, got)
	}
}

func TestStoreAuthSecretAndAudience(t *testing.T) {
	e := storeSetup(t)
	ctx := context.Background()
	org, p1 := e.f.OrgID, e.f.GatewayID
	approle, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	jwt, err := e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("jwt"))
	require.NoError(t, err)
	aud := e.jwt("aud")
	aud.AuthConfig = map[string]string{"role": "r", "audience": "openbao"}
	withAud, err := e.svc.CreateSecretStore(e.ctx, e.p, aud)
	require.NoError(t, err)
	k8s := e.jwt("k8s")
	k8s.AuthMethod = "kubernetes"
	kube, err := e.svc.CreateSecretStore(e.ctx, e.p, k8s)
	require.NoError(t, err)
	tok, err := e.svc.CreateSecretStore(e.ctx, e.p, credential.SecretStoreInput{Name: "tok", Address: "https://v",
		AuthMethod: "token", AuthSecret: "tok-marker", PoolIDs: []uuid.UUID{p1}})
	require.NoError(t, err)
	orgB := dbtest.Org(t, e.pool)

	secret, err := e.svc.StoreAuthSecret(ctx, org, p1, approle.ID)
	require.NoError(t, err)
	if secret != authMarker {
		t.Fatal("approle store gives back another secret")
	}
	secret, err = e.svc.StoreAuthSecret(ctx, org, p1, tok.ID)
	require.NoError(t, err)
	if secret != "tok-marker" {
		t.Fatal("token store gives back another secret")
	}
	for name, c := range map[string]struct {
		org, pool, store uuid.UUID
		want             error
	}{
		"pool not offered": {org, e.f.OtherGatewayID, approle.ID, apperr.ErrNotFound},
		"other org":        {orgB, p1, approle.ID, apperr.ErrNotFound},
		"unknown store":    {org, p1, uuid.New(), apperr.ErrNotFound},
		"jwt":              {org, p1, jwt.ID, apperr.ErrFailedPrecondition},
		"kubernetes":       {org, p1, kube.ID, apperr.ErrFailedPrecondition},
	} {
		secret, err := e.svc.StoreAuthSecret(ctx, c.org, c.pool, c.store)
		assert.ErrorIs(t, err, c.want, name)
		assert.Empty(t, secret, name)
	}

	store, err := e.svc.WorkloadStore(ctx, org, p1, jwt.ID, secrets.MaterialJWT)
	require.NoError(t, err)
	assert.Equal(t, "vault", store.AuthConfig["audience"])
	store, err = e.svc.WorkloadStore(ctx, org, p1, withAud.ID, secrets.MaterialJWT)
	require.NoError(t, err)
	assert.Equal(t, "openbao", store.AuthConfig["audience"])
	for name, c := range map[string]struct {
		org, pool, store uuid.UUID
		want             error
	}{
		"pool not offered": {org, e.f.OtherGatewayID, jwt.ID, apperr.ErrNotFound},
		"other org":        {orgB, p1, jwt.ID, apperr.ErrNotFound},
		"approle":          {org, p1, approle.ID, apperr.ErrFailedPrecondition},
		"kubernetes":       {org, p1, kube.ID, apperr.ErrFailedPrecondition},
		"token":            {org, p1, tok.ID, apperr.ErrFailedPrecondition},
	} {
		_, err := e.svc.WorkloadStore(ctx, c.org, c.pool, c.store, secrets.MaterialJWT)
		assert.ErrorIs(t, err, c.want, name)
	}
}

func TestWorkloadClaims(t *testing.T) {
	org, pool, inst := uuid.New(), uuid.New(), uuid.New()
	now := time.Unix(1_800_000_000, 0)
	c := credential.WorkloadClaims("https://werbot.example", org, pool, inst, "vault", now)
	assert.Equal(t, "https://werbot.example", c["iss"])
	assert.Equal(t, "gateway:"+pool.String()+"/"+inst.String(), c["sub"])
	assert.Equal(t, "vault", c["aud"])
	assert.Equal(t, pool.String(), c["werbot_pool"])
	assert.Equal(t, org.String(), c["werbot_org"])
	assert.Equal(t, now.Unix(), c["iat"])
	assert.Equal(t, now.Unix()+300, c["exp"])
	assert.Equal(t, 5*time.Minute, credential.WorkloadJWTTTL)
	jti, err := uuid.Parse(c["jti"].(string))
	require.NoError(t, err)
	assert.Equal(t, uuid.Version(7), jti.Version())
	assert.NotEqual(t, c["jti"], credential.WorkloadClaims("i", org, pool, inst, "vault", now)["jti"])
	assert.Len(t, c, 8)
}
