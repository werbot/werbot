package keystore_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// orgGrants are the grants of a store by organization, beside a license.
type orgGrants struct {
	mu       sync.Mutex
	orgs     map[uuid.UUID][2]bool
	license  [2]bool
	deadline time.Duration // what the last asked context had left
}

func (g *orgGrants) grants() keystore.Grants {
	return keystore.Grants{
		Org: func(ctx context.Context, orgID uuid.UUID) (enforce, configure bool) {
			g.mu.Lock()
			defer g.mu.Unlock()
			at, _ := ctx.Deadline()
			g.deadline = time.Until(at)
			return g.orgs[orgID][0], g.orgs[orgID][1]
		},
		License: func() (enforce, configure bool) {
			g.mu.Lock()
			defer g.mu.Unlock()
			return g.license[0], g.license[1]
		},
	}
}

func (g *orgGrants) set(orgID uuid.UUID, enforce, configure bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.orgs[orgID] = [2]bool{enforce, configure}
}

// TestRegistryGrantByOrg: a key of an organization is made and signs by the
// grant of that organization, a key of the server by the license.
func TestRegistryGrantByOrg(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	g := &orgGrants{orgs: map[uuid.UUID][2]bool{a: {true, true}, b: {true, true}}, license: [2]bool{true, true}}
	r := keystore.NewRegistry(metrics.NewRegistry())
	st := &countingStore{Store: keystoretest.New("test")}
	inner := st.Store.(*keystoretest.Store)
	require.NoError(t, r.Add(st, g.grants()))
	sign := func(org uuid.UUID, ref string, pub *ecdsa.PublicKey, of ...keystore.Owner) error {
		_, err := r.Signer("test", org, ref, pub, of...).Sign(rand.Reader, digest("x"), crypto.SHA256)
		return err
	}
	refA, pubA, err := r.Create(t.Context(), "test", a, "k")
	require.NoError(t, err)
	refB, pubB, err := r.Create(t.Context(), "test", b, "k")
	require.NoError(t, err)
	require.NoError(t, sign(b, refB, pubB), "positive control: B signs while its plan has the function")

	g.set(b, false, false)
	require.NoError(t, sign(a, refA, pubA), "A keeps signing")
	assert.Greater(t, g.deadline, keystore.SignTimeout-time.Second, "the grant is asked within SignTimeout")
	assert.LessOrEqual(t, g.deadline, keystore.SignTimeout, "the grant is asked within SignTimeout")
	resolves, signs, creates := inner.Resolves.Load(), inner.Signs.Load(), st.creates.Load()
	err = sign(b, refB, pubB)
	require.ErrorIs(t, err, keystore.ErrUnavailable)
	require.EqualError(t, err, "key store unavailable: test not licensed")
	_, _, err = r.Create(t.Context(), "test", b, "k")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Equal(t, [3]int64{resolves, signs, creates}, [3]int64{inner.Resolves.Load(), inner.Signs.Load(), st.creates.Load()}, "no store call for B")

	require.NoError(t, sign(b, refB, pubB, keystore.ServerKey), "a key of the server signs by the license")
	_, _, err = r.Create(t.Context(), "test", b, "k", keystore.ServerKey)
	require.NoError(t, err, "and is made by it")

	g.set(b, true, false)
	require.NoError(t, sign(b, refB, pubB), "a frozen or unknown plan keeps signing")
	_, _, err = r.Create(t.Context(), "test", b, "k")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "but makes no key")

	g.license = [2]bool{}
	require.ErrorIs(t, sign(b, refB, pubB, keystore.ServerKey), keystore.ErrUnavailable, "without the license the server key does not sign")
	_, _, err = r.Create(t.Context(), "test", a, "k", keystore.ServerKey)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
}
