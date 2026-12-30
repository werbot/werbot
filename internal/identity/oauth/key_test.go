package oauth_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestEnsureSigningKeyOnce: concurrent first uses converge on one built-in
// key with a sealed CryptoKey; a key of an earlier version gets the
// CryptoKey it had (SHA-256 of its DER), so codes in flight stay valid.
func TestEnsureSigningKeyOnce(t *testing.T) {
	ctx := context.Background()
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	box := testBox(t)

	const n = 4
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = oauth.EnsureSigningKey(ctx, app, box) })
	}
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i])
	}
	require.NoError(t, oauth.EnsureSigningKey(ctx, app, box))
	var rows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM oauth_signing_key WHERE generation = 1 AND key_store IS NULL
		AND ciphertext IS NOT NULL AND crypto_ciphertext IS NOT NULL AND rotation_state = 'standby'`).Scan(&rows))
	assert.Equal(t, 1, rows)

	a, err := oauth.LoadKeys(ctx, app, box, nil)
	require.NoError(t, err)
	b, err := oauth.LoadKeys(ctx, app, box, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, a.Signing(time.Now()).ID())
	assert.Equal(t, a.Signing(time.Now()).ID(), b.Signing(time.Now()).ID(), "every replica loads the same key")
	assert.Equal(t, a.CryptoKey(), b.CryptoKey())
	assert.NotEqual(t, derCryptoKey(t, pool), a.CryptoKey(), "a new installation gets a random CryptoKey")

	_, err = pool.Exec(ctx, `UPDATE oauth_signing_key SET crypto_ciphertext = NULL, crypto_key_id = NULL`)
	require.NoError(t, err)
	require.NoError(t, oauth.EnsureSigningKey(ctx, app, box))
	old, err := oauth.LoadKeys(ctx, app, box, nil)
	require.NoError(t, err)
	assert.Equal(t, derCryptoKey(t, pool), old.CryptoKey(), "an earlier key keeps the CryptoKey of its DER")
	assert.Equal(t, a.Signing(time.Now()).ID(), old.Signing(time.Now()).ID(), "the backfill keeps the key")
}

// derCryptoKey is the CryptoKey stage 9 derived: SHA-256 of a prefix and
// the DER of the stored built-in key.
func derCryptoKey(t *testing.T, pool *pgxpool.Pool) [32]byte {
	t.Helper()
	var ct []byte
	var keyID string
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT ciphertext, key_id FROM oauth_signing_key").Scan(&ct, &keyID))
	der, err := testBox(t).Open(ct, keyID)
	require.NoError(t, err)
	return sha256.Sum256(append([]byte("werbot-oauth-crypto"), der...))
}

func TestSigningKeySealed(t *testing.T) {
	ctx := context.Background()
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	box := testBox(t)
	keys := loadKeys(t, app)

	var (
		ct, cryptoCT       []byte
		keyID, cryptoKeyID string
		jwkJSON            []byte
	)
	require.NoError(t, pool.QueryRow(ctx, "SELECT ciphertext, key_id, public_jwk, crypto_ciphertext, crypto_key_id FROM oauth_signing_key").
		Scan(&ct, &keyID, &jwkJSON, &cryptoCT, &cryptoKeyID))
	assert.Equal(t, box.KeyID(), keyID)
	der, err := box.Open(ct, keyID)
	require.NoError(t, err)
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	require.NoError(t, err)
	priv, ok := parsed.(*ecdsa.PrivateKey)
	require.True(t, ok)
	assert.False(t, bytes.Contains(ct, der), "private key must be sealed, not stored raw")
	scalar, err := priv.Bytes()
	require.NoError(t, err)
	assert.False(t, bytes.Contains(ct, scalar), "private scalar must not appear in the row")
	assert.True(t, priv.PublicKey.Equal(keys.Signing(time.Now()).Public()), "the sealed key is the signing key")

	crypto, err := box.Open(cryptoCT, cryptoKeyID)
	require.NoError(t, err)
	want := keys.CryptoKey()
	assert.Equal(t, want[:], crypto)
	assert.False(t, bytes.Contains(cryptoCT, crypto), "the CryptoKey must be sealed")

	var jwk map[string]any
	require.NoError(t, json.Unmarshal(jwkJSON, &jwk))
	assert.NotContains(t, jwk, "d")
	assert.Equal(t, "EC", jwk["kty"])
	assert.Equal(t, "P-256", jwk["crv"])
	assert.Equal(t, keys.Signing(time.Now()).ID(), jwk["kid"])
}
