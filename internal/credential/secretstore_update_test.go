package credential_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestUpdateSecretStore(t *testing.T) {
	e := storeSetup(t)
	created, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	ct, _ := e.sealed(t, created.ID)

	in := e.approle()
	in.Name, in.AuthSecret = "other", ""
	in.Namespace = "team"
	in.KVMounts = map[string]int{"kv": 1}
	in.PoolIDs = []uuid.UUID{e.f.GatewayID, e.f.OtherGatewayID}
	got, err := e.svc.UpdateSecretStore(e.ctx, e.p, created.ID, in)
	require.NoError(t, err)
	assert.Equal(t, "main", got.Name, "the name never changes")
	assert.Equal(t, "team", got.Namespace)
	assert.Equal(t, map[string]int{"kv": 1}, got.KVMounts)
	assert.Equal(t, in.PoolIDs, got.PoolIDs)
	assert.True(t, got.HasAuthSecret)
	kept, _ := e.sealed(t, created.ID)
	assert.Equal(t, ct, kept, "an empty auth secret keeps the stored one")
	data := e.auditData(t, "secret_store.update", created.ID)
	assert.Equal(t, map[string]any{"name": "main", "kind": "vault", "address": "https://vault.example:8200", "auth_method": "approle"}, data)

	in = e.jwt("main")
	got, err = e.svc.UpdateSecretStore(e.ctx, e.p, created.ID, in)
	require.NoError(t, err)
	assert.False(t, got.HasAuthSecret)
	gone, keyID := e.sealed(t, created.ID)
	assert.Nil(t, gone, "jwt drops the stored secret")
	assert.Nil(t, keyID)

	in.AuthMethod, in.AuthConfig = "token", nil
	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, created.ID, in)
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument, "token without a new or stored secret")

	in.AuthSecret = "tok"
	got, err = e.svc.UpdateSecretStore(e.ctx, e.p, created.ID, in)
	require.NoError(t, err)
	assert.True(t, got.HasAuthSecret)

	in = e.approle()
	in.AuthSecret = ""
	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, created.ID, in)
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument, "a token never becomes a secret_id")

	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, uuid.New(), e.jwt("main"))
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	bad := e.jwt("main")
	bad.Address = "ftp://v"
	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, created.ID, bad)
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)

	before, err := e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	foreign := dbtest.Gateway(t, e.pool, dbtest.Org(t, e.pool), "gw-x")
	for name, pools := range map[string][]uuid.UUID{
		"pool of another org": {e.f.GatewayID, foreign},
		"duplicate pool":      {e.f.GatewayID, e.f.GatewayID},
	} {
		in := e.jwt("main")
		in.PoolIDs = pools
		_, err = e.svc.UpdateSecretStore(e.ctx, e.p, created.ID, in)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	after, err := e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	assert.Equal(t, before, after, "refused pools change nothing")
}

// TestUpdateSecretStoreAddressNeedsSecret: the sealed secret of an approle or
// token store never follows a new address or ca_pem silently (Ruling G7).
func TestUpdateSecretStoreAddressNeedsSecret(t *testing.T) {
	e := storeSetup(t)
	tok := credential.SecretStoreInput{Name: "tok", Address: "https://vault.example", AuthMethod: "token", AuthSecret: "t",
		PoolIDs: []uuid.UUID{e.f.GatewayID}}
	for _, in := range []credential.SecretStoreInput{e.approle(), tok} {
		s, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
		require.NoError(t, err)
		ct, _ := e.sealed(t, s.ID)

		moved := in
		moved.AuthSecret, moved.Address = "", "https://evil.example"
		_, err = e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, moved)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, in.AuthMethod+" address")

		ca := in
		ca.AuthSecret, ca.CAPEM = "", string(certKey(t))
		_, err = e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, ca)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, in.AuthMethod+" ca_pem")

		after, _ := e.sealed(t, s.ID)
		assert.Equal(t, ct, after)

		moved.AuthSecret = "new"
		_, err = e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, moved)
		require.NoError(t, err, "a new secret goes with the new address")
		same := moved
		same.AuthSecret, same.Namespace = "", "ns"
		_, err = e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, same)
		assert.NoError(t, err, "other fields keep the stored secret")
	}
}

func TestDeleteSecretStoreInUse(t *testing.T) {
	e := storeSetup(t)
	s, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, "vault://main/secret/app#password"))
	assert.ErrorIs(t, e.svc.DeleteSecretStore(e.ctx, e.p, s.ID), credential.ErrStoreInUse)

	require.NoError(t, e.svc.Clear(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary))
	require.NoError(t, e.svc.DeleteSecretStore(e.ctx, e.p, s.ID))
	data := e.auditData(t, "secret_store.delete", s.ID)
	assert.Equal(t, map[string]any{"name": "main", "kind": "vault", "address": "https://vault.example:8200", "auth_method": "approle"}, data)
	list, err := e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	assert.Empty(t, list)
	assert.ErrorIs(t, e.svc.DeleteSecretStore(e.ctx, e.p, s.ID), apperr.ErrNotFound)
}

// TestDeleteSecretStoreInUseOrgScoped: refs of another organization to a
// store of the same name never block a delete.
func TestDeleteSecretStoreInUseOrgScoped(t *testing.T) {
	e := storeSetup(t)
	a, err := e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("main"))
	require.NoError(t, err)
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("main-2"))
	require.NoError(t, err)
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, "vault://main-2/kv/a#k"))

	orgB := dbtest.Org(t, e.pool)
	pB := principal.Principal{UserID: dbtest.User(t, e.pool, orgB, principal.RoleOwner), OrgID: orgB, Role: principal.RoleOwner}
	ctxB := principal.With(context.Background(), pB)
	gwB := dbtest.Gateway(t, e.pool, orgB, "gw")
	resB := dbtest.Resource(t, e.pool, orgB, "db", nil)
	_, err = e.pool.Exec(context.Background(), "UPDATE resource SET gateway_id = $1 WHERE id = $2", gwB, resB)
	require.NoError(t, err)
	inB := e.jwt("main")
	inB.PoolIDs = []uuid.UUID{gwB}
	_, err = e.svc.CreateSecretStore(ctxB, pB, inB)
	require.NoError(t, err)
	require.NoError(t, e.svc.SetRef(ctxB, orgB, resB, credential.SlotPrimary, connector.CredentialPassword, "vault://main/kv/a#k"))

	assert.NoError(t, e.svc.DeleteSecretStore(e.ctx, e.p, a.ID), "org B refs and a main-2 ref do not hold main of org A")
}

// TestUpdateStoreKeepsSecret: the stored secret of a non-vault store stays
// only with the same method, address, ca_pem and auth_config (C18); vault
// keeps the P3 rule and text.
func TestUpdateStoreKeepsSecret(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	s, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "key"))
	require.NoError(t, err)
	ct, _ := e.sealed(t, s.ID)
	same := e.fake("main", "key")
	same.AuthSecret = ""
	same.PoolIDs = []uuid.UUID{e.f.GatewayID, e.f.OtherGatewayID}
	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, same)
	require.NoError(t, err, "control: same settings keep the secret")

	for name, mutate := range map[string]func(*credential.SecretStoreInput){
		"address":     func(in *credential.SecretStoreInput) { in.Address = "https://other.example" },
		"ca_pem":      func(in *credential.SecretStoreInput) { in.CAPEM = string(certKey(t)) },
		"auth_config": func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"audience": "other"} },
		"method":      func(in *credential.SecretStoreInput) { in.AuthMethod = "password" },
	} {
		in := same
		mutate(&in)
		_, err := e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, in)
		assert.ErrorIs(t, err, credential.ErrSecretNeeded, name)
	}
	kept, _ := e.sealed(t, s.ID)
	assert.Equal(t, ct, kept)

	vlt := e.approle()
	vlt.Name = "vlt"
	v, err := e.svc.CreateSecretStore(e.ctx, e.p, vlt)
	require.NoError(t, err)
	vct, _ := e.sealed(t, v.ID)
	in := vlt
	in.AuthSecret, in.AuthConfig = "", map[string]string{"role_id": "r2"}
	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, v.ID, in)
	require.NoError(t, err, "vault: a new role_id keeps the secret (P3)")
	in.Address = "https://evil.example"
	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, v.ID, in)
	assert.EqualError(t, err, "invalid argument: changing the address or ca_pem needs the auth secret again")
	kept, _ = e.sealed(t, v.ID)
	assert.Equal(t, vct, kept)
}
