package app

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestBootstrapEnsuresSigningKey: werbot migrate (no box) makes no AS key;
// the server's bootstrap makes one, with its sealed CryptoKey, once.
func TestBootstrapEnsuresSigningKey(t *testing.T) {
	pool, url := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	require.NoError(t, err)
	keys := func() (n int) {
		require.NoError(t, sys.QueryRow(ctx, "SELECT count(*) FROM oauth_signing_key WHERE crypto_ciphertext IS NOT NULL").Scan(&n))
		return n
	}

	_, err = bootstrap(ctx, url, nil, nil)
	require.NoError(t, err)
	assert.Zero(t, keys(), "migrate makes no AS key")
	for range 2 {
		_, err = bootstrap(ctx, url, box, nil)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, keys())
}
