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
)

const fakeRef = "fake://main/db#k"

// refs is the stored ref of the primary slot of res, "" without one.
func (e storeEnv) ref(t *testing.T, res uuid.UUID) string {
	t.Helper()
	refs, err := e.svc.Refs(e.ctx, e.f.OrgID, []uuid.UUID{res})
	require.NoError(t, err)
	return refs[res][credential.SlotPrimary]
}

func TestSetRefSchemes(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	s, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "cert"))
	require.NoError(t, err)
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("vlt"))
	require.NoError(t, err)
	res := e.f.ResourceID
	setRef := func(ref string) error {
		return e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, ref)
	}

	require.NoError(t, setRef(fakeRef), "control: a ref of the store's scheme")
	assert.Equal(t, fakeRef, e.ref(t, res))
	for ref, want := range map[string]error{
		"vault://main/s/p#k":           credential.ErrSchemeMismatch,
		"fake://vlt/db#k":              credential.ErrSchemeMismatch,
		"fake://main/db#k?version=bad": apperr.ErrInvalidArgument,
		"nope://main/db#k":             apperr.ErrInvalidArgument,
	} {
		assert.ErrorIs(t, setRef(ref), want, ref)
	}
	e.svc.License = grant(false, false)
	assert.ErrorIs(t, setRef("fake://main/other#k"), credential.ErrNotLicensed)
	assert.Equal(t, fakeRef, e.ref(t, res), "refused refs change nothing")
	assert.ErrorIs(t, e.svc.DeleteSecretStore(e.ctx, e.p, s.ID), credential.ErrStoreInUse)
}

// TestSetRefLicenseExpired: with an expired license a new ref to a licensed
// kind is a change and refused; clearing, values and vault refs work (C17).
func TestSetRefLicenseExpired(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	_, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "cert"))
	require.NoError(t, err)
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("vlt"))
	require.NoError(t, err)
	res := e.f.ResourceID
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, fakeRef),
		"control: a ref while licensed")

	e.svc.License = grant(true, false)
	err = e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, "fake://main/other#k")
	assert.ErrorIs(t, err, credential.ErrLicenseExpired)
	assert.Equal(t, fakeRef, e.ref(t, res))
	require.NoError(t, e.svc.Clear(e.ctx, e.f.OrgID, res, credential.SlotPrimary))
	assert.ErrorIs(t, e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, fakeRef),
		credential.ErrLicenseExpired)
	assert.Empty(t, e.ref(t, res))
	require.NoError(t, e.svc.Set(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, []byte("pw")))
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, "vault://vlt/secret/app#k"))
}

// TestStoreRefsAnyScheme: in-use and the pool snapshot match refs of every
// scheme by the store name only.
func TestStoreRefsAnyScheme(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	ids := map[string]uuid.UUID{}
	for _, in := range []credential.SecretStoreInput{e.fake("main", "cert"), e.fake("mainx", "cert"), e.jwt("vlt")} {
		s, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
		require.NoError(t, err)
		ids[in.Name] = s.ID
	}
	res1 := e.f.ResourceID
	res2 := dbtest.Resource(t, e.pool, e.f.OrgID, "db2", nil)
	_, err := e.pool.Exec(context.Background(), "UPDATE resource SET gateway_id = $1 WHERE id = $2", e.f.GatewayID, res2)
	require.NoError(t, err)
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, res1, credential.SlotPrimary, connector.CredentialPassword, "fake://mainx/db#k"))
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, res2, credential.SlotPrimary, connector.CredentialPassword, "vault://vlt/secret/app#k"))

	snap, err := e.svc.SnapshotStores(e.ctx, e.f.OrgID, e.f.GatewayID)
	require.NoError(t, err)
	got := map[string][]uuid.UUID{}
	for _, s := range snap {
		got[s.Name] = s.ResourceIDs
	}
	assert.Equal(t, map[string][]uuid.UUID{"main": {}, "mainx": {res1}, "vlt": {res2}}, got)

	assert.ErrorIs(t, e.svc.DeleteSecretStore(e.ctx, e.p, ids["mainx"]), credential.ErrStoreInUse)
	assert.ErrorIs(t, e.svc.DeleteSecretStore(e.ctx, e.p, ids["vlt"]), credential.ErrStoreInUse)
	assert.NoError(t, e.svc.DeleteSecretStore(e.ctx, e.p, ids["main"]), "a mainx ref does not hold main")
}
