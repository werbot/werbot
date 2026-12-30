package identity

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// newCAKey makes the next key of a rotation of orgID's CA of purpose: an
// ed25519 key sealed with the key of orgID when keyStore is "", else a P-256
// key in the organization's key store keyStore.
func (s *Service) newCAKey(ctx context.Context, orgID uuid.UUID, purpose, keyStore string) (caKey, error) {
	if keyStore == "" {
		ct, keyID, pub, err := s.sealNewCAKey(ctx, orgID)
		return caKey{ciphertext: ct, keyID: &keyID, pub: pub}, err
	}
	ref, pub, err := s.createStoreKey(ctx, orgID, purpose, keyStore)
	if err != nil {
		return caKey{}, err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return caKey{}, err
	}
	return caKey{store: &keyStore, ref: &ref, pub: sshca.AuthorizedKey(sshPub)}, nil
}

// createStoreKey makes a P-256 key of orgID for purpose in the key store
// kind; the registry checks the grant (of orgID, or the license for the key of
// the authorization server) and signs with the key once before it is used. A
// store failure is errKeyStoreUnavailable, its cause is logged.
func (s *Service) createStoreKey(ctx context.Context, orgID uuid.UUID, purpose, kind string) (string, *ecdsa.PublicKey, error) {
	if s.cfg.KeyStores == nil {
		return "", nil, fmt.Errorf("unknown key store %q: %w", kind, apperr.ErrInvalidArgument)
	}
	owner := keystore.OrgKey
	if purpose == CAPurposeOAuth {
		owner = keystore.ServerKey
	}
	ref, pub, err := s.cfg.KeyStores.Create(ctx, kind, orgID, keystore.Name(purpose, time.Now()), owner)
	if errors.Is(err, keystore.ErrUnavailable) {
		s.logger().Warn("key store key creation failed", "org_id", orgID, "kind", kind, "error", err)
		return "", nil, errKeyStoreUnavailable
	}
	return ref, pub, err
}

// logOrphan logs the key store key ref of kind that a failed rotation leaves
// unused. It is never deleted automatically.
func (s *Service) logOrphan(kind string, ref *string, err error) {
	if err != nil && ref != nil {
		s.logger().Warn("orphaned key store key", "kind", kind, "ref", *ref)
	}
}
