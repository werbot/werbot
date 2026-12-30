package identity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestStoreKeysFollowOrgPlan: an organization whose plan lost the key store
// signs with no key there and makes none, another one goes on. The key of the
// authorization server follows the license: the same organization may still
// move it into its store.
func TestStoreKeysFollowOrgPlan(t *testing.T) {
	svc, pool, a := rotationStand(t)
	b, rig, ctx := dbtest.Seed(t, pool), newStoreRig(t), context.Background()
	svc.cfg.KeyStores = rig.reg
	require.NoError(t, oauth.EnsureSigningKey(ctx, svc.pool, svc.cfg.Box))
	host := func(f dbtest.Fixture) error {
		_, _, err := svc.SignHostCert(ctx, f.OrgID, newHostKey(t), []string{"db1"}, 1)
		return err
	}
	for _, f := range []dbtest.Fixture{a, b} {
		_, err := svc.StartRotation(ctx, f.Principal(f.OwnerID), CAPurposeHost, "test")
		require.NoError(t, err)
		before := rig.st.Signs.Load()
		require.NoError(t, host(f), "positive control: the plan has the store")
		assert.Equal(t, before+1, rig.st.Signs.Load())
	}

	rig.lost = b.OrgID
	calls := rig.counts()
	require.ErrorIs(t, host(b), errKeyStoreUnavailable)
	_, err := svc.StartRotation(ctx, b.Principal(b.OwnerID), CAPurposeTarget, "test")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	require.EqualError(t, err, "feature not licensed: permission denied")
	assert.Equal(t, calls, rig.counts(), "no store call for B")
	require.NoError(t, host(a), "A signs")

	admin := b.Principal(b.OwnerID)
	admin.InstanceAdmin = true
	setInstanceAdmin(t, pool, b.OwnerID, true)
	ca, err := svc.StartRotation(ctx, admin, CAPurposeOAuth, "test")
	require.NoError(t, err, "the key of the authorization server follows the license")
	assert.Equal(t, "test", ca.NextKeyStore)
	_, err = svc.FinishRotation(ctx, admin, CAPurposeOAuth, true)
	require.NoError(t, err)

	rig.enforce.Store(false)
	calls = rig.counts()
	_, err = svc.StartRotation(ctx, admin, CAPurposeOAuth, "test")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "without the license it is not made either")
	assert.Equal(t, calls, rig.counts())
}
