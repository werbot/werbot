package keystore_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// panicStore hands out signers that panic while panics is set.
type panicStore struct {
	*keystoretest.Store
	panics bool
}

func (s *panicStore) Signer(ctx context.Context, orgID uuid.UUID, ref string) (crypto.Signer, error) {
	inner, err := s.Store.Signer(ctx, orgID, ref)
	if err != nil || !s.panics {
		return inner, err
	}
	return panicSigner{inner}, nil
}

// panicSigner panics on Sign.
type panicSigner struct{ crypto.Signer }

func (panicSigner) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) { panic("store bug") }

func TestRegistrySignerPanic(t *testing.T) {
	m := metrics.NewRegistry()
	r := keystore.NewRegistry(m)
	st := &panicStore{Store: keystoretest.New("test")}
	require.NoError(t, r.Add(st, granted().grants()))
	org := uuid.New()
	ref, pub, err := r.Create(t.Context(), "test", org, "k")
	require.NoError(t, err)
	s := r.Signer("test", org, ref, pub)

	st.panics = true
	_, err = s.Sign(rand.Reader, digest("x"), crypto.SHA256)
	require.ErrorIs(t, err, keystore.ErrUnavailable)
	assert.EqualError(t, err, "key store unavailable: test: signer panicked", "the panic value is not echoed")
	assert.Contains(t, scrape(t, m), `werbot_key_store_sign_errors_total{kind="test"} 1`)

	_, _, err = r.Create(t.Context(), "test", org, "k")
	require.ErrorIs(t, err, keystore.ErrUnavailable, "a panicking self-check fails Create")

	st.panics = false
	resolves := st.Resolves.Load()
	_, err = s.Sign(rand.Reader, digest("x"), crypto.SHA256)
	require.NoError(t, err, "the process survived and the panicking signer was dropped")
	assert.Equal(t, resolves+1, st.Resolves.Load())
}
