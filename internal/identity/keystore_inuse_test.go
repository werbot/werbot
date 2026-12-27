package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestKeyStoreInUse: a store kind is in use by an organization while one of
// its CA keys or the AS key, current or next, is held there.
func TestKeyStoreInUse(t *testing.T) {
	svc, pool, f := rotationStand(t)
	svc.cfg.KeyStores = newStoreRig(t).reg
	ctx := context.Background()
	require.NoError(t, oauth.EnsureSigningKey(ctx, svc.pool, svc.cfg.Box))
	g := dbtest.Seed(t, pool)
	inUse := func(org uuid.UUID, kind string) bool {
		t.Helper()
		used, err := svc.KeyStoreInUse(ctx, org, kind)
		require.NoError(t, err)
		return used
	}
	admin := func(f dbtest.Fixture) principal.Principal {
		p := f.Principal(f.OwnerID)
		p.InstanceAdmin = true
		setInstanceAdmin(t, pool, f.OwnerID, true)
		return p
	}
	rotate := func(p dbtest.Fixture, purpose, keyStore string) {
		t.Helper()
		_, err := svc.StartRotation(ctx, admin(p), purpose, keyStore)
		require.NoError(t, err)
		_, err = svc.FinishRotation(ctx, admin(p), purpose, true)
		require.NoError(t, err)
	}

	_, err := svc.StartRotation(ctx, g.Principal(g.OwnerID), CAPurposeHost, "test")
	require.NoError(t, err)
	assert.True(t, inUse(g.OrgID, "test"), "a next CA key")
	assert.False(t, inUse(f.OrgID, "test"), "another organization")
	assert.False(t, inUse(g.OrgID, "nope"), "another kind")
	_, err = svc.FinishRotation(ctx, g.Principal(g.OwnerID), CAPurposeHost, true)
	require.NoError(t, err)
	assert.True(t, inUse(g.OrgID, "test"), "a current CA key")

	_, err = svc.StartRotation(ctx, admin(f), CAPurposeOAuth, "test")
	require.NoError(t, err)
	assert.True(t, inUse(f.OrgID, "test"), "the next AS key")
	assert.False(t, inUse(dbtest.Seed(t, pool).OrgID, "test"), "another organization's AS key")
	_, err = svc.FinishRotation(ctx, admin(f), CAPurposeOAuth, true)
	require.NoError(t, err)
	assert.True(t, inUse(f.OrgID, "test"), "the current AS key")
	rotate(f, CAPurposeOAuth, "")
	assert.False(t, inUse(f.OrgID, "test"), "the AS key back in a built-in key")
	rotate(g, CAPurposeHost, "")
	assert.False(t, inUse(g.OrgID, "test"), "the CA key back in a built-in key")
}
