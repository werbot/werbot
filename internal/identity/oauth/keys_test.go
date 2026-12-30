package oauth_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// publicJWK is the public_jwk column of pub: its RFC 7638 kid and the JWK.
func publicJWK(t *testing.T, pub *ecdsa.PublicKey) (kid string, jwk []byte) {
	t.Helper()
	sum, err := (&jose.JSONWebKey{Key: pub}).Thumbprint(crypto.SHA256)
	require.NoError(t, err)
	kid = base64.RawURLEncoding.EncodeToString(sum)
	jwk, err = (&jose.JSONWebKey{Key: pub, KeyID: kid, Algorithm: string(jose.ES256), Use: "sig"}).MarshalJSON()
	require.NoError(t, err)
	return kid, jwk
}

// verifyJWT checks token with pub and returns its kid.
func verifyJWT(t *testing.T, token string, pub crypto.PublicKey) string {
	t.Helper()
	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	_, err = jws.Verify(pub)
	require.NoError(t, err)
	return jws.Signatures[0].Header.KeyID
}

// TestKeysBuiltin: the built-in key signs, is the only key of All() and
// its kid is the one in the row.
func TestKeysBuiltin(t *testing.T) {
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	keys := loadKeys(t, app)
	var kid string
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT public_jwk->>'kid' FROM oauth_signing_key").Scan(&kid))

	k := keys.Signing(time.Now())
	assert.Equal(t, kid, k.ID())
	assert.Equal(t, []*oauth.SigningKey{k}, keys.All())
	token, err := keys.SignJWT(map[string]any{"sub": "s"})
	require.NoError(t, err)
	assert.Equal(t, kid, verifyJWT(t, token, k.Public()))
	_, isPriv := k.Key().(*ecdsa.PrivateKey)
	assert.False(t, isPriv, "op signs through an opaque signer")
}

// TestOAuthCryptoKeyStable: Reload and a finished rotation keep the
// CryptoKey: a code made before is redeemed by a replica that loaded the
// keys afterwards.
func TestOAuthCryptoKeyStable(t *testing.T) {
	s := newStand(t)
	before := s.keys.CryptoKey()
	require.NoError(t, s.keys.Reload(context.Background()))
	assert.Equal(t, before, s.keys.CryptoKey())

	code, verifier := login(t, s, s.fx.MemberID)
	_, srvB := serveProvider(t, s.app, loadKeys(t, s.app), nil, s.srv.URL)
	tr := exchangeCode(t, srvB, code, verifier, testRedirect)
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)

	code, verifier = login(t, s, s.fx.MemberID) // before a finished rotation
	k, err := oauth.GenerateKey(testBox(t))
	require.NoError(t, err)
	_, err = start(t, s.pool, k, time.Now())
	require.NoError(t, err)
	_, err = finish(t, s.pool, true, time.Now())
	require.NoError(t, err)
	after := loadKeys(t, s.app)
	require.NotEqual(t, s.key.ID(), after.Signing(time.Now()).ID())
	assert.Equal(t, before, after.CryptoKey(), "a rotation keeps the CryptoKey")
	_, srvC := serveProvider(t, s.app, after, nil, s.srv.URL)
	tr = exchangeCode(t, srvC, code, verifier, testRedirect)
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
}

// rotateBuiltin stores a built-in next key of pool and returns it with its kid.
func rotateBuiltin(t *testing.T, pool *pgxpool.Pool) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	ct, keyID, err := testBox(t).Seal(der)
	require.NoError(t, err)
	kid, jwk := publicJWK(t, &priv.PublicKey)
	_, err = pool.Exec(context.Background(), `UPDATE oauth_signing_key SET next_ciphertext = $1, next_key_id = $2, next_public_jwk = $3,
		rotation_state = 'rotating', rotation_started_at = now()`, ct, keyID, jwk)
	require.NoError(t, err)
	return priv, kid
}

// TestAccessTokenVerifierByKID: the verifier picks the key of All() by kid:
// a token of the next key passes once it is loaded; an unknown kid or a kid
// of another key of the set is refused.
func TestAccessTokenVerifierByKID(t *testing.T) {
	s := newStand(t)
	ctx := context.Background()
	claims := func() map[string]any {
		return map[string]any{"iss": s.srv.URL, "sub": uuid.NewString(), "aud": []string{oauth.Audience}, "jti": uuid.NewString(),
			"werbot_org": uuid.NewString(), "exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix()}
	}
	_, err := s.p.VerifyAccessToken(ctx, sign(t, jose.ES256, s.key.Key(), s.key.ID(), claims()))
	require.NoError(t, err, "the current key")

	next, kid := rotateBuiltin(t, s.pool)
	_, err = s.p.VerifyAccessToken(ctx, sign(t, jose.ES256, next, kid, claims()))
	require.Error(t, err, "the next key before the reload")
	require.NoError(t, s.keys.Reload(ctx))
	require.Len(t, s.keys.All(), 2)
	_, err = s.p.VerifyAccessToken(ctx, sign(t, jose.ES256, next, kid, claims()))
	require.NoError(t, err, "the next key after the reload")
	_, err = s.p.VerifyAccessToken(ctx, sign(t, jose.ES256, next, "unknown", claims()))
	require.Error(t, err, "an unknown kid")
	_, err = s.p.VerifyAccessToken(ctx, sign(t, jose.ES256, s.key.Key(), "unknown", claims()))
	require.Error(t, err, "an unknown kid on a token of the current key")
	_, err = s.p.VerifyAccessToken(ctx, sign(t, jose.ES256, next, s.key.ID(), claims()))
	require.Error(t, err, "the kid of the other key")
	assert.Equal(t, s.key.ID(), s.keys.Signing(time.Now()).ID(), "the current key still signs")
}

// TestJWKSServesNextKey: while a rotation runs, /oauth/keys serves the
// current and the next key, current first, so relying parties trust the
// next key before it signs.
func TestJWKSServesNextKey(t *testing.T) {
	s := newStand(t)
	_, kid := rotateBuiltin(t, s.pool)
	require.NoError(t, s.keys.Reload(context.Background()))
	body, _ := getJSON(t, s.srv.URL+"/oauth/keys")
	var set jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal(body, &set))
	kids := make([]string, len(set.Keys))
	for i, k := range set.Keys {
		kids[i] = k.KeyID
		assert.True(t, k.IsPublic())
	}
	assert.Equal(t, []string{s.key.ID(), kid}, kids)
}

// TestReloadFailureKeepsKeys: a Reload that fails keeps the loaded keys.
func TestReloadFailureKeepsKeys(t *testing.T) {
	s := newStand(t)
	ctx := context.Background()
	rotateBuiltin(t, s.pool)
	require.NoError(t, s.keys.Reload(ctx))
	all := s.keys.All()
	require.Len(t, all, 2)
	_, err := s.pool.Exec(ctx, `UPDATE oauth_signing_key SET next_key_id = 'unknown-box-key'`)
	require.NoError(t, err)
	require.Error(t, s.keys.Reload(ctx))
	assert.Equal(t, all, s.keys.All())
	assert.Same(t, all[0], s.keys.Signing(time.Now()))
}

// granted are the grants of a store every organization may use.
func granted() keystore.Grants {
	return keystore.Grants{License: func() (bool, bool) { return true, true },
		Org: func(context.Context, uuid.UUID) (bool, bool) { return true, true }}
}

// storeKey moves the signing key of pool into store (kind "test") of org
// and returns its public key.
func storeKey(t *testing.T, pool *pgxpool.Pool, stores *keystore.Registry, org uuid.UUID) *ecdsa.PublicKey {
	t.Helper()
	ref, pub, err := stores.Create(context.Background(), "test", org, "werbot-oauth-test")
	require.NoError(t, err)
	_, jwk := publicJWK(t, pub)
	_, err = pool.Exec(context.Background(), `UPDATE oauth_signing_key SET ciphertext = NULL, key_id = NULL, key_store = 'test',
		key_ref = $1, org_id = $2, public_jwk = $3`, ref, org, jwk)
	require.NoError(t, err)
	return pub
}

// TestKeysStoreKey: a key in a key store loads without a store call and
// signs through the registry; without a registry, an unregistered kind or a
// failing store it fails closed with key store unavailable.
func TestKeysStoreKey(t *testing.T) {
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	ctx := context.Background()
	org := dbtest.Org(t, pool)
	st := keystoretest.New("test")
	stores := keystore.NewRegistry(metrics.NewRegistry())
	require.NoError(t, stores.Add(st, granted()))
	loadKeys(t, app)
	pub := storeKey(t, pool, stores, org)
	signsAtCreate, resolvesAtCreate := st.Signs.Load(), st.Resolves.Load() // Create self-checks the key

	keys, err := oauth.LoadKeys(ctx, app, testBox(t), stores)
	require.NoError(t, err)
	assert.Equal(t, resolvesAtCreate, st.Resolves.Load(), "loading calls no store")
	token, err := keys.SignJWT(map[string]any{"sub": "s"})
	require.NoError(t, err)
	assert.Equal(t, keys.Signing(time.Now()).ID(), verifyJWT(t, token, pub))
	assert.Equal(t, signsAtCreate+1, st.Signs.Load())

	st.Err = errors.New("store down")
	_, err = keys.SignJWT(map[string]any{"sub": "s"})
	require.ErrorIs(t, err, keystore.ErrUnavailable)
	require.ErrorIs(t, err, apperr.ErrUnavailable, "callers answer Unavailable")
	assert.EqualError(t, err, "key store unavailable: unavailable", "no store or provider text")

	empty, err := oauth.LoadKeys(ctx, app, testBox(t), keystore.NewRegistry(metrics.NewRegistry()))
	require.NoError(t, err)
	_, err = empty.SignJWT(map[string]any{"sub": "s"})
	require.ErrorIs(t, err, keystore.ErrUnavailable, "an unregistered kind")
	assert.EqualError(t, err, "key store unavailable: unavailable", "an unregistered kind")

	_, err = oauth.LoadKeys(ctx, app, testBox(t), nil)
	require.ErrorIs(t, err, keystore.ErrUnavailable, "no registry")
}
