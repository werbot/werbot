package modules

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestKeyStoreFollowsPlan: a key store of a module serves the organizations
// whose plan has its feature; a frozen or unknown plan signs and makes no key;
// a key of the server follows the license alone.
func TestKeyStoreFollowsPlan(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureKMS), b: planOf(sdk.FeatureKMS)})
	g := grants{sdk.FeatureKMS: full}
	reg := keystore.NewRegistry(metrics.NewRegistry())
	newTestHost(t, Config{KeyStores: reg, Plans: plans}, g, keyStoreModule(nil, sdkKeyStore{keystoretest.New("test"), sdk.FeatureKMS}))
	create := func(org uuid.UUID, owner ...keystore.Owner) error {
		_, _, err := reg.Create(t.Context(), "test", org, "k", owner...)
		return err
	}
	ref, pub, err := reg.Create(t.Context(), "test", b, "k")
	require.NoError(t, err)
	d := sha256.Sum256([]byte("x"))
	signFor := func(org uuid.UUID, owner ...keystore.Owner) error {
		_, err := reg.Signer("test", org, ref, pub, owner...).Sign(rand.Reader, d[:], crypto.SHA256)
		return err
	}
	sign := func(owner ...keystore.Owner) error { return signFor(b, owner...) }
	require.NoError(t, sign(), "positive control: the plan of B has kms")

	src.set(plans, b, planOf(sdk.FeatureWORM))
	require.NoError(t, create(a), "A")
	require.ErrorIs(t, create(b), apperr.ErrPermissionDenied)
	require.ErrorIs(t, sign(), keystore.ErrUnavailable)
	require.NoError(t, sign(keystore.ServerKey))
	require.NoError(t, create(b, keystore.ServerKey))

	src.set(plans, b, sdk.Plan{Features: []sdk.Feature{sdk.FeatureKMS}, State: sdk.PlanFrozen})
	require.NoError(t, sign(), "a frozen plan signs")
	require.ErrorIs(t, create(b), apperr.ErrFailedPrecondition, "and makes no key")

	src.mu.Lock()
	src.err = errors.New("down")
	src.mu.Unlock()
	unknown := uuid.New() // never asked before: no last known plan
	require.NoError(t, signFor(unknown), "an unknown plan signs")
	require.ErrorIs(t, create(unknown), apperr.ErrFailedPrecondition, "and makes no key")

	g[sdk.FeatureKMS] = sdk.Grant{}
	require.ErrorIs(t, sign(keystore.ServerKey), keystore.ErrUnavailable, "no license, no signature")
	require.ErrorIs(t, create(a, keystore.ServerKey), apperr.ErrPermissionDenied)
}

// TestRecordingLockFollowsPlan: a module locks the recordings of the
// organizations whose plan has its feature. An unknown plan locks, a caller
// who gave up gets no other answer, and holds are asked whatever the plan.
func TestRecordingLockFollowsPlan(t *testing.T) {
	a, b, unknown := uuid.New(), uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureWORM), b: {}})
	locks, hook := session.NewLocks(), &lockHook{}
	var h sdk.Host
	store := session.NewRecordings(nil, session.StaticStores(recstore.NewFS(t.TempDir()), "fs"), nil, nil, nil, nil).ModuleStore()
	newTestHost(t, Config{Locks: locks, Recordings: store, Plans: plans}, grants{sdk.FeatureWORM: full}, lockModule(&h, hook))
	locked := func(ctx context.Context, org uuid.UUID) bool {
		t.Helper()
		until, err := locks.OnFinish(ctx, recordings.Recording{OrgID: org, SessionID: uuid.New()})
		require.NoError(t, err)
		return !until.IsZero()
	}
	assert.True(t, locked(t.Context(), a), "positive control: A has worm")
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	assert.False(t, locked(gone, b), "the plan is loaded although the caller gave up")
	assert.False(t, locked(t.Context(), b))
	assert.Equal(t, 1, hook.finishes, "no module code runs for B")
	held, err := locks.Held(t.Context(), recordings.Recording{OrgID: b})
	require.NoError(t, err)
	assert.True(t, held, "a hold of B is asked")

	src.mu.Lock()
	src.err = errors.New("down")
	src.mu.Unlock()
	assert.True(t, locked(t.Context(), unknown), "an unknown plan locks")
}
