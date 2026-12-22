package credential_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// TestStoresFollowOrgGrant: the stores of a licensed kind follow the grant of
// their organization: B without the function makes, changes, references and
// uses none, and may delete one; A keeps all of it. The grant is asked while
// no connection of the pool is in use.
func TestStoresFollowOrgGrant(t *testing.T) {
	a := storeSetup(t)
	b := a // the same server, another organization
	b.f = dbtest.Seed(t, a.pool)
	b.p = b.f.Principal(b.f.OwnerID)
	b.ctx = principal.With(context.Background(), b.p)
	full := sdk.Grant{Enforce: true, Configure: true}
	grants := map[uuid.UUID]sdk.Grant{a.f.OrgID: full, b.f.OrgID: full}
	var inUse int32
	a.svc.License = func(_ context.Context, orgID uuid.UUID, _ sdk.Feature) sdk.Grant {
		inUse = max(inUse, a.pool.Stat().AcquiredConns())
		return grants[orgID]
	}
	stores := map[uuid.UUID]credential.SecretStore{}
	use := func(e storeEnv, name string) map[string]error {
		_, create := e.svc.CreateSecretStore(e.ctx, e.p, e.fake(name, "cert"))
		_, update := e.svc.UpdateSecretStore(e.ctx, e.p, stores[e.f.OrgID].ID, e.fake("main", "key"))
		ref := e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, fakeRef)
		_, secret := e.svc.StoreAuthSecret(e.ctx, e.f.OrgID, e.f.GatewayID, stores[e.f.OrgID].ID)
		return map[string]error{"create": create, "update": update, "ref": ref, "secret": secret}
	}
	for _, e := range []storeEnv{a, b} {
		s, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "key"))
		require.NoError(t, err)
		stores[e.f.OrgID] = s
	}
	for name, err := range use(b, "more") {
		require.NoError(t, err, "positive control: B has the function: %s", name)
	}
	require.NoError(t, b.svc.Clear(b.ctx, b.f.OrgID, b.f.ResourceID, credential.SlotPrimary))

	grants[b.f.OrgID] = sdk.Grant{}
	for name, err := range use(b, "again") {
		require.ErrorIs(t, err, credential.ErrNotLicensed, "B: %s", name)
	}
	assert.Empty(t, b.ref(t, b.f.ResourceID))
	assert.Equal(t, 2, b.count(t, "SELECT count(*) FROM secret_store WHERE org_id = $1", b.f.OrgID))
	for name, err := range use(a, "more") {
		require.NoError(t, err, "A: %s", name)
	}

	grants[b.f.OrgID] = sdk.Grant{Enforce: true} // frozen, or unknown
	got := use(b, "again")
	require.NoError(t, got["secret"], "a store in use keeps working")
	for _, name := range []string{"create", "update", "ref"} {
		require.ErrorIs(t, got[name], credential.ErrLicenseExpired, "B: %s", name)
	}

	grants[b.f.OrgID] = sdk.Grant{}
	require.NoError(t, b.svc.DeleteSecretStore(b.ctx, b.p, stores[b.f.OrgID].ID), "B may delete")
	assert.Zero(t, inUse, "no transaction is open while the plan may be loaded")
}

// TestStoreAsksPlanOfItsKind: making a vault store and serving its session
// material ask for no plan while a licensed kind is registered; a store of the
// licensed kind asks once per call, for the organization of the call.
func TestStoreAsksPlanOfItsKind(t *testing.T) {
	e := storeSetup(t)
	var asked []uuid.UUID
	e.svc.License = func(_ context.Context, orgID uuid.UUID, _ sdk.Feature) sdk.Grant {
		asked = append(asked, orgID)
		return sdk.Grant{Enforce: true, Configure: true}
	}
	org, pool := e.f.OrgID, e.f.GatewayID
	create := func(in credential.SecretStoreInput, calls ...uuid.UUID) uuid.UUID {
		t.Helper()
		asked = nil
		s, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
		require.NoError(t, err)
		assert.Equal(t, calls, asked, "create %s", in.Name)
		asked = nil
		return s.ID
	}
	secret := func(id uuid.UUID, calls ...uuid.UUID) {
		t.Helper()
		got, err := e.svc.StoreAuthSecret(e.ctx, org, pool, id)
		require.NoError(t, err)
		assert.Equal(t, authMarker, got)
		assert.Equal(t, calls, asked, "auth secret")
	}
	secret(create(e.approle()))
	_, err := e.svc.WorkloadStore(e.ctx, org, pool, create(e.jwt("vlt")), secrets.MaterialJWT)
	require.NoError(t, err)
	assert.Empty(t, asked, "workload identity")
	secret(create(e.fake("fake", "key"), org), org)
}
