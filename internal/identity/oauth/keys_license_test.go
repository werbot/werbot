package oauth_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestStoreKeyFollowsLicense: the key of the server signs tokens by the
// license, whatever the plan of the organization whose store holds it; without
// the license it does not sign.
func TestStoreKeyFollowsLicense(t *testing.T) {
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	ctx := context.Background()
	holder, other := dbtest.Org(t, pool), dbtest.Org(t, pool)
	licensed, planned := true, map[uuid.UUID]bool{holder: true, other: true}
	st, stores := keystoretest.New("test"), keystore.NewRegistry(metrics.NewRegistry())
	require.NoError(t, stores.Add(st, keystore.Grants{
		License: func() (bool, bool) { return licensed, licensed },
		Org: func(_ context.Context, org uuid.UUID) (bool, bool) {
			return licensed && planned[org], licensed && planned[org]
		},
	}))
	loadKeys(t, app)
	pub := storeKey(t, pool, stores, holder)
	keys, err := oauth.LoadKeys(ctx, app, testBox(t), stores)
	require.NoError(t, err)
	sign := func() error {
		token, err := keys.SignJWT(map[string]any{"sub": "s"})
		if err == nil {
			verifyJWT(t, token, pub)
		}
		return err
	}
	require.NoError(t, sign(), "positive control")

	planned[holder] = false
	d := sha256.Sum256([]byte("x"))
	_, err = stores.Signer("test", holder, "any", pub).Sign(rand.Reader, d[:], crypto.SHA256)
	require.ErrorIs(t, err, keystore.ErrUnavailable, "a key of the holder itself does not sign any more")
	require.NoError(t, sign(), "the key of the server does")

	licensed = false
	signs := st.Signs.Load()
	require.ErrorIs(t, sign(), apperr.ErrUnavailable, "without the license")
	assert.Equal(t, signs, st.Signs.Load(), "no store call")
}
