package sdk

import (
	"context"
	"crypto"
	"time"

	"github.com/google/uuid"
)

// KeySignTimeout bounds one Sign of a KeyStore signer: a store's signer runs
// its request under context.WithTimeout(context.Background(), KeySignTimeout).
// The core gives up on a Sign at this limit too.
const KeySignTimeout = 5 * time.Second

// KeyStore is a kind of external key store (KMS, HSM) the core keeps CA and
// OAuth signing keys in; a module adds it with Host.AddKeyStore. A store has
// one configuration per organization, kept by its module. Modules implement
// KeyStore: its method set is frozen in v1.
type KeyStore interface {
	// Kind names the store in key_store columns: ^[a-z][a-z0-9_]{0,31}$.
	Kind() string
	// Feature gates the store: the core calls it only while the feature is
	// enforced and creates keys only while it is also configurable.
	Feature() Feature
	// Create makes a new ECDSA P-256 key name in orgID's store and returns
	// its reference and public key. The core signs with it once and checks
	// the signature before it uses the key.
	Create(ctx context.Context, orgID uuid.UUID, name string) (keyRef string, pub crypto.PublicKey, err error)
	// Signer returns a signer of keyRef in orgID's store. Its Sign takes a
	// SHA-256 digest and crypto.SHA256 and returns an ASN.1 DER signature.
	// Errors and signatures must not hold the store's secrets.
	Signer(ctx context.Context, orgID uuid.UUID, keyRef string) (crypto.Signer, error)
}
