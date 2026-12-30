package keystore_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

func TestRegistrySignTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, st, _ := newRegistry(t, granted())
		org := uuid.New()
		ref, pub, err := r.Create(t.Context(), "test", org, "k")
		require.NoError(t, err)
		s := r.Signer("test", org, ref, pub)

		st.Delay = keystore.SignTimeout - time.Second
		_, err = s.Sign(rand.Reader, digest("x"), crypto.SHA256)
		require.NoError(t, err, "positive control: a slow store within the timeout")

		st.Delay = keystore.SignTimeout + time.Second
		start := time.Now()
		_, err = s.Sign(rand.Reader, digest("x"), crypto.SHA256)
		require.ErrorIs(t, err, keystore.ErrUnavailable)
		assert.Equal(t, keystore.SignTimeout, time.Since(start), "the caller waits no longer than SignTimeout")
		signs := st.Signs.Load()
		time.Sleep(2 * time.Second) // the abandoned store call ends
		require.Equal(t, signs+1, st.Signs.Load())

		st.Delay = 0
		resolves := st.Resolves.Load()
		_, err = s.Sign(rand.Reader, digest("x"), crypto.SHA256)
		require.NoError(t, err)
		assert.Equal(t, resolves+1, st.Resolves.Load(), "a timeout drops the cached store signer")
	})
}

// deadlineStore records the deadlines of the ctx its store calls get.
type deadlineStore struct {
	*keystoretest.Store
	create, resolve time.Time
}

func (s *deadlineStore) Create(ctx context.Context, orgID uuid.UUID, name string) (string, crypto.PublicKey, error) {
	s.create, _ = ctx.Deadline()
	return s.Store.Create(ctx, orgID, name)
}

func (s *deadlineStore) Signer(ctx context.Context, orgID uuid.UUID, ref string) (crypto.Signer, error) {
	s.resolve, _ = ctx.Deadline()
	return s.Store.Signer(ctx, orgID, ref)
}

func TestRegistryCreateTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := keystore.NewRegistry(metrics.NewRegistry())
		st := &deadlineStore{Store: keystoretest.New("test")}
		require.NoError(t, r.Add(st, granted().grants()))

		start := time.Now()
		_, _, err := r.Create(t.Context(), "test", uuid.New(), "k")
		require.NoError(t, err, "positive control")
		assert.Equal(t, start.Add(keystore.SignTimeout), st.create, "the store call is bounded by SignTimeout")
		assert.Equal(t, start.Add(keystore.SignTimeout), st.resolve, "the self-check is bounded by SignTimeout")

		st.Delay = keystore.SignTimeout + time.Second
		start = time.Now()
		_, _, err = r.Create(t.Context(), "test", uuid.New(), "k")
		require.ErrorIs(t, err, keystore.ErrUnavailable)
		assert.Equal(t, keystore.SignTimeout, time.Since(start), "a slow self-check fails at SignTimeout")
		signs := st.Signs.Load()
		time.Sleep(2 * time.Second) // the abandoned store call ends
		require.Equal(t, signs+1, st.Signs.Load())
	})
}
