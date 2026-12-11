package oauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/cryptosigner"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// SigningKey is an ES256 key of the authorization server: built in (sealed
// in oauth_signing_key) or held by a key store. It implements op.SigningKey;
// its public half is served at /oauth/keys.
type SigningKey struct {
	id     string // RFC 7638 thumbprint of pub
	pub    *ecdsa.PublicKey
	opaque jose.OpaqueSigner // signs through the key's crypto.Signer
}

// newSigningKey wraps s, whose public key is pub.
func newSigningKey(s crypto.Signer, pub *ecdsa.PublicKey) (*SigningKey, error) {
	id, err := thumbprint(pub)
	if err != nil {
		return nil, err
	}
	return &SigningKey{id: id, pub: pub, opaque: cryptosigner.Opaque(s)}, nil
}

// EnsureSigningKey creates the built-in signing key and the sealed
// op.Config.CryptoKey on first use (bootstrap step 5). A key made before the
// CryptoKey was stored gets the one it had: SHA-256 of its DER, so codes in
// flight at the upgrade stay valid. It runs under db.BootstrapLock;
// concurrent first calls still converge on one key: the first insert wins.
func EnsureSigningKey(ctx context.Context, pool *pgxpool.Pool, box *secretbox.Box) error {
	err := dbx.System(ctx, pool, dbx.ReasonBootstrap, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		row, err := q.GetSigningKey(ctx)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return createSigningKey(ctx, q, box)
		case err != nil:
			return err
		case row.CryptoCiphertext == nil:
			return backfillCryptoKey(ctx, q, box, row)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("ensure oauth signing key: %w", err)
	}
	return nil
}

func createSigningKey(ctx context.Context, q *dbq.Queries, box *secretbox.Box) error {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	id, err := thumbprint(&priv.PublicKey)
	if err != nil {
		return err
	}
	jwk, err := (&jose.JSONWebKey{Key: &priv.PublicKey, KeyID: id, Algorithm: string(jose.ES256), Use: "sig"}).MarshalJSON()
	if err != nil {
		return err
	}
	ct, keyID, err := box.Seal(der)
	if err != nil {
		return err
	}
	cryptoKey := make([]byte, 32)
	_, _ = crand.Read(cryptoKey) // never fails
	cryptoCT, cryptoKeyID, err := box.Seal(cryptoKey)
	if err != nil {
		return err
	}
	return q.InsertSigningKey(ctx, dbq.InsertSigningKeyParams{Ciphertext: ct, KeyID: keyID, PublicJwk: jwk,
		CryptoCiphertext: cryptoCT, CryptoKeyID: cryptoKeyID})
}

// backfillCryptoKey stores the CryptoKey the built-in key of row had.
func backfillCryptoKey(ctx context.Context, q *dbq.Queries, box *secretbox.Box, row dbq.OauthSigningKey) error {
	if row.KeyID == nil {
		return errors.New("no built-in key to derive the CryptoKey from")
	}
	der, err := box.Open(row.Ciphertext, *row.KeyID)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(append([]byte("werbot-oauth-crypto"), der...))
	ct, keyID, err := box.Seal(sum[:])
	if err != nil {
		return err
	}
	return q.SetSigningCryptoKey(ctx, dbq.SetSigningCryptoKeyParams{CryptoCiphertext: ct, CryptoKeyID: keyID})
}

// openBuiltin opens a built-in key sealed by box.
func openBuiltin(box *secretbox.Box, ct []byte, keyID string) (*SigningKey, error) {
	der, err := box.Open(ct, keyID)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	priv, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || priv.Curve != elliptic.P256() {
		return nil, errors.New("stored key is not an ECDSA P-256 key")
	}
	return newSigningKey(priv, &priv.PublicKey)
}

// thumbprint is the RFC 7638 JWK thumbprint (SHA-256, base64url).
func thumbprint(pub *ecdsa.PublicKey) (string, error) {
	sum, err := (&jose.JSONWebKey{Key: pub}).Thumbprint(crypto.SHA256)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sum), nil
}

// SignatureAlgorithm implements op.SigningKey.
func (*SigningKey) SignatureAlgorithm() jose.SignatureAlgorithm { return jose.ES256 }

// Key implements op.SigningKey: an opaque signer, go-jose converts its
// ASN.1 signatures.
func (k *SigningKey) Key() any { return k.opaque }

// ID implements op.SigningKey: the JWK kid.
func (k *SigningKey) ID() string { return k.id }

// Public is the public key.
func (k *SigningKey) Public() crypto.PublicKey { return k.pub }

// publicKey is the verification half of a SigningKey (op.Key).
type publicKey struct{ k *SigningKey }

func (p publicKey) ID() string                       { return p.k.id }
func (publicKey) Algorithm() jose.SignatureAlgorithm { return jose.ES256 }
func (publicKey) Use() string                        { return "sig" }
func (p publicKey) Key() any                         { return p.k.pub }
