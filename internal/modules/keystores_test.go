package modules

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// sdkKeyStore is a keystoretest store of feature f.
type sdkKeyStore struct {
	*keystoretest.Store
	f sdk.Feature
}

func (s sdkKeyStore) Feature() sdk.Feature { return s.f }

// keyStoreModule "m" of feature kms adds stores in Init and keeps its Host in *h.
func keyStoreModule(h *sdk.Host, stores ...sdk.KeyStore) sdk.Module {
	return sdk.Module{Name: "m", Features: []sdk.Feature{sdk.FeatureKMS}, Init: func(_ context.Context, host sdk.Host) error {
		if h != nil {
			*h = host
		}
		for _, s := range stores {
			host.AddKeyStore(s)
		}
		return nil
	}}
}

// The core bounds every store signature by the timeout the SDK promises to modules.
func TestKeySignTimeoutMatchesSDK(t *testing.T) {
	assert.Equal(t, sdk.KeySignTimeout, keystore.SignTimeout)
}

func TestHostAddKeyStore(t *testing.T) {
	store := func(kind string, f sdk.Feature) sdk.KeyStore { return sdkKeyStore{keystoretest.New(kind), f} }
	add := func(reg *keystore.Registry, g grants, stores ...sdk.KeyStore) func() {
		return func() { newTestHost(t, Config{KeyStores: reg}, g, keyStoreModule(nil, stores...)) }
	}

	t.Run("grant", func(t *testing.T) {
		g := grants{sdk.FeatureKMS: {Enforce: true, Configure: true}}
		reg := keystore.NewRegistry(metrics.NewRegistry())
		add(reg, g, store("test", sdk.FeatureKMS))()
		assert.Equal(t, []string{"test"}, reg.Kinds())
		_, _, err := reg.Create(t.Context(), "test", uuid.New(), "k")
		require.NoError(t, err, "positive control: the module's grant")

		g[sdk.FeatureKMS] = sdk.Grant{Enforce: true}
		_, _, err = reg.Create(t.Context(), "test", uuid.New(), "k")
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "the grant is read on every call")
		g[sdk.FeatureKMS] = sdk.Grant{}
		_, _, err = reg.Create(t.Context(), "test", uuid.New(), "k")
		require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	})

	t.Run("refused", func(t *testing.T) {
		reg := keystore.NewRegistry(metrics.NewRegistry())
		assert.NotPanics(t, add(reg, grants{}, store("test", sdk.FeatureKMS)), "positive control: unlicensed stores register too")
		assert.PanicsWithValue(t, `sdk: key store "test" already registered`, add(reg, grants{}, store("test", sdk.FeatureKMS)))
		assert.PanicsWithValue(t, `sdk: key store feature "worm" not in module "m"`, add(reg, grants{}, store("aws_kms", sdk.FeatureWORM)))
		assert.PanicsWithValue(t, `sdk: key store feature "" not in module "m"`, add(reg, grants{}, store("aws_kms", "")))
		assert.PanicsWithValue(t, `sdk: invalid key store kind "AWS"`, add(reg, grants{}, store("AWS", sdk.FeatureKMS)))
		assert.PanicsWithValue(t, "sdk: nil key store", add(reg, grants{}, nil))
		assert.Equal(t, []string{"test"}, reg.Kinds(), "refused stores are not added")
	})

	t.Run("outside Init", func(t *testing.T) {
		reg := keystore.NewRegistry(metrics.NewRegistry())
		var h sdk.Host
		newTestHost(t, Config{KeyStores: reg}, grants{}, keyStoreModule(&h))
		assert.PanicsWithValue(t, "sdk: AddKeyStore called outside Init", func() { h.AddKeyStore(store("test", sdk.FeatureKMS)) })
		assert.Empty(t, reg.Kinds())
	})
}

func TestHostKeyStoreInUse(t *testing.T) {
	org := uuid.New()
	var asked []string
	inUse := func(_ context.Context, orgID uuid.UUID, kind string) (bool, error) {
		asked = append(asked, orgID.String()+"/"+kind)
		return kind == "aws_kms", nil
	}
	var h sdk.Host
	newTestHost(t, Config{KeyStoreInUse: inUse}, grants{}, keyStoreModule(&h))
	used, err := h.KeyStoreInUse(t.Context(), org, "aws_kms")
	require.NoError(t, err)
	assert.True(t, used)
	used, err = h.KeyStoreInUse(t.Context(), org, "gcp_kms")
	require.NoError(t, err)
	assert.False(t, used)
	assert.Equal(t, []string{org.String() + "/aws_kms", org.String() + "/gcp_kms"}, asked)

	newTestHost(t, Config{}, grants{}, keyStoreModule(&h))
	used, err = h.KeyStoreInUse(t.Context(), org, "aws_kms")
	require.EqualError(t, err, "sdk: key store use not served", "fails closed without the core check")
	assert.False(t, used)
}
