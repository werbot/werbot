package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Keys are the signing keys of the authorization server as stored: the
// current key, the next one while a rotation runs, and the CryptoKey of
// op. Reload swaps them in at once; readers never block.
type Keys struct {
	pool   *pgxpool.Pool
	box    *secretbox.Box
	stores *keystore.Registry // signs with keys in a key store; nil: none
	set    atomic.Pointer[keySet]
}

type keySet struct {
	current, next *SigningKey
	crypto        [32]byte
}

// material is where a key is: sealed (ciphertext, keyID) or in a key store
// (store, ref), with the public JWK. The table CHECKs pair the columns.
type material struct {
	ciphertext        []byte
	keyID, store, ref *string
	jwk               []byte
}

// LoadKeys loads the keys EnsureSigningKey made. It calls no key store: the
// public key of a store key is its public_jwk; it signs through stores.
func LoadKeys(ctx context.Context, pool *pgxpool.Pool, box *secretbox.Box, stores *keystore.Registry) (*Keys, error) {
	k := &Keys{pool: pool, box: box, stores: stores}
	if err := k.Reload(ctx); err != nil {
		return nil, err
	}
	return k, nil
}

// Reload reads the keys again (after werbot_oauth_key_changed).
func (k *Keys) Reload(ctx context.Context) error {
	var row dbq.OauthSigningKey
	err := dbx.System(ctx, k.pool, dbx.ReasonBootstrap, func(tx pgx.Tx) (err error) {
		row, err = dbq.New(tx).GetSigningKey(ctx)
		return err
	})
	if err != nil {
		return fmt.Errorf("load oauth signing keys: %w", err)
	}
	set, err := k.open(row)
	if err != nil {
		return fmt.Errorf("load oauth signing keys: %w", err)
	}
	k.set.Store(set)
	return nil
}

func (k *Keys) open(row dbq.OauthSigningKey) (*keySet, error) {
	if row.CryptoKeyID == nil {
		return nil, errors.New("no CryptoKey: run bootstrap first")
	}
	crypto, err := k.box.Open(row.CryptoCiphertext, *row.CryptoKeyID)
	if err != nil {
		return nil, err
	}
	if len(crypto) != 32 {
		return nil, errors.New("stored CryptoKey is not 32 bytes")
	}
	set := &keySet{crypto: [32]byte(crypto)}
	if set.current, err = k.openKey(material{row.Ciphertext, row.KeyID, row.KeyStore, row.KeyRef, row.PublicJwk}, row.OrgID); err != nil {
		return nil, err
	}
	if row.NextPublicJwk != nil {
		next := material{row.NextCiphertext, row.NextKeyID, row.NextKeyStore, row.NextKeyRef, row.NextPublicJwk}
		if set.next, err = k.openKey(next, row.OrgID); err != nil {
			return nil, err
		}
	}
	return set, nil
}

// openKey opens a built-in key, or wraps a store key in the lazy signer of
// stores: without stores it is keystore.ErrUnavailable.
func (k *Keys) openKey(m material, orgID *uuid.UUID) (*SigningKey, error) {
	if m.ref == nil {
		return openBuiltin(k.box, m.ciphertext, *m.keyID)
	}
	if k.stores == nil {
		return nil, keystore.ErrUnavailable
	}
	pub, err := jwkPublic(m.jwk)
	if err != nil {
		return nil, err
	}
	return newSigningKey(k.stores.Signer(*m.store, *orgID, *m.ref, pub), pub)
}

// jwkPublic parses a public P-256 JWK.
func jwkPublic(raw []byte) (*ecdsa.PublicKey, error) {
	var jwk jose.JSONWebKey
	if err := jwk.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	pub, ok := jwk.Key.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("stored public key is not an ECDSA P-256 key")
	}
	return pub, nil
}

// Signing is the key that signs at now: the current one (the rotation rule
// comes with the rotation).
func (k *Keys) Signing(time.Time) *SigningKey { return k.set.Load().current }

// All are the keys tokens verify with (JWKS): current, then next.
func (k *Keys) All() []*SigningKey {
	s := k.set.Load()
	if s.next == nil {
		return []*SigningKey{s.current}
	}
	return []*SigningKey{s.current, s.next}
}

// CryptoKey is op.Config.CryptoKey: stored once, never rotated.
func (k *Keys) CryptoKey() [32]byte { return k.set.Load().crypto }

// SignJWT signs claims with the key that signs now.
func (k *Keys) SignJWT(claims map[string]any) (string, error) {
	return k.Signing(time.Now()).SignJWT(claims)
}

// errUnknownKey: the token names no key of the set.
var errUnknownKey = errors.New("oauth: unknown signing key")

// kidKeySet is the oidc.KeySet of the access token verifier: the key of
// All() the token's kid names.
type kidKeySet struct{ keys *Keys }

func (s kidKeySet) VerifySignature(_ context.Context, jws *jose.JSONWebSignature) ([]byte, error) {
	if len(jws.Signatures) != 1 {
		return nil, errUnknownKey
	}
	kid := jws.Signatures[0].Header.KeyID
	for _, key := range s.keys.All() {
		if key.id == kid {
			return jws.Verify(key.pub)
		}
	}
	return nil, errUnknownKey
}
