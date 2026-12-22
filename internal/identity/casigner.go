package identity

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// errKeyStoreUnavailable refuses a signature by a CA key whose key store
// cannot sign now (error, timeout, not registered, not licensed or not in the
// plan of the organization). The store's own error is logged, never returned;
// no built-in key signs instead.
var errKeyStoreUnavailable = fmt.Errorf("key store unavailable: %w", apperr.ErrUnavailable)

// caKey is one CA key of an org_ca row: sealed with the key of the
// organization or, before that existed, by Box (ciphertext, keyID), or held by
// a key store (store, ref).
type caKey struct {
	ciphertext        []byte
	keyID, store, ref *string
	pub               string
}

// currentKey is the current key of r.
func currentKey(r dbq.GetOrgCARow) caKey {
	return caKey{ciphertext: r.Ciphertext, keyID: r.KeyID, store: r.KeyStore, ref: r.KeyRef, pub: r.PublicKey}
}

// nextKey is the next key of r, which is rotating.
func nextKey(r dbq.GetOrgCARow) caKey {
	return caKey{ciphertext: r.NextCiphertext, keyID: r.NextKeyID, store: r.NextKeyStore, ref: r.NextKeyRef, pub: *r.NextPublicKey}
}

// caSigner returns the signer of k, a CA key of orgID. Signers are cached by
// public key: a public key names exactly one key, so rotation needs no
// eviction. A key store signer checks the grant of orgID on every signature.
func (s *Service) caSigner(ctx context.Context, orgID uuid.UUID, k caKey) (ssh.Signer, error) {
	if ca, ok := s.cas.Load(k.pub); ok {
		return ca.(ssh.Signer), nil
	}
	ca, err := s.newCASigner(ctx, orgID, k)
	if err != nil {
		return nil, err
	}
	if sshca.AuthorizedKey(ca.PublicKey()) != k.pub {
		return nil, errors.New("org CA: stored key does not match its public key")
	}
	got, _ := s.cas.LoadOrStore(k.pub, ca)
	return got.(ssh.Signer), nil
}

func (s *Service) newCASigner(ctx context.Context, orgID uuid.UUID, k caKey) (ssh.Signer, error) {
	switch {
	case k.ref != nil && k.store != nil:
		return s.storeSigner(orgID, *k.store, *k.ref, k.pub)
	case k.keyID != nil:
		ca, err := s.openCAKey(ctx, orgID, k.ciphertext, *k.keyID)
		if err != nil {
			return nil, fmt.Errorf("org CA: %w", err)
		}
		return ca, nil
	}
	return nil, errors.New("org CA: no key")
}

// openCAKey opens a sealed CA seed of orgID into its signer.
func (s *Service) openCAKey(ctx context.Context, orgID uuid.UUID, ct []byte, keyID string) (ssh.Signer, error) {
	seed, err := s.cfg.Keys.Open(ctx, orgID, ct, keyID)
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("stored key is not an ed25519 seed")
	}
	return ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(seed))
}

// storeSigner is the registry's lazy signer of the P-256 key ref of orgID in
// the store kind: it calls no store until it signs.
func (s *Service) storeSigner(orgID uuid.UUID, kind, ref, pub string) (ssh.Signer, error) {
	if s.cfg.KeyStores == nil {
		s.logger().Warn("CA key in a key store, but the server has no key store registry", "org_id", orgID, "kind", kind)
		return nil, errKeyStoreUnavailable
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pub))
	if err != nil {
		return nil, fmt.Errorf("org CA: %w", err)
	}
	var ecKey *ecdsa.PublicKey
	if c, ok := key.(ssh.CryptoPublicKey); ok {
		ecKey, _ = c.CryptoPublicKey().(*ecdsa.PublicKey)
	}
	if ecKey == nil {
		return nil, errors.New("org CA: key store key is not ECDSA")
	}
	return ssh.NewSignerFromSigner(s.cfg.KeyStores.Signer(kind, orgID, ref, ecKey))
}

// signError maps a failed CA signature of orgID: a key store failure becomes
// errKeyStoreUnavailable, its cause goes to the log.
func (s *Service) signError(orgID uuid.UUID, err error) error {
	if !errors.Is(err, keystore.ErrUnavailable) {
		return err
	}
	s.logger().Warn("CA signature failed", "org_id", orgID, "error", err)
	return errKeyStoreUnavailable
}
