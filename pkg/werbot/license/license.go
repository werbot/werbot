// Package license exposes the Werbot Enterprise license format to tools
// outside this module, such as werbot-license, which cannot import
// internal/platform/license. It forwards to that package and adds nothing;
// core production code does not import it.
package license

import (
	"crypto"
	"crypto/ed25519"
	"slices"
	"time"

	"github.com/werbot/werbot/internal/platform/license"
)

type (
	// Payload is the signed body of a license.
	Payload = license.Payload
	// Limits caps active people and agents; 0 means no limit.
	Limits = license.Limits
	// Status is the lifecycle state of a license at a moment.
	Status = license.Status
	// State is a license and its status at a moment.
	State = license.State
)

// MaxTokenBytes bounds a token after trimming surrounding whitespace.
const MaxTokenBytes = license.MaxTokenBytes

// Errors returned by Parse, Verify and Sign.
var (
	ErrMalformed         = license.ErrMalformed
	ErrUnknownKey        = license.ErrUnknownKey
	ErrBadSignature      = license.ErrBadSignature
	ErrWrongInstallation = license.ErrWrongInstallation
	ErrExpired           = license.ErrExpired
)

// Parse splits a token and checks its shape; it does not verify the
// signature. It returns the payload, the signed bytes and the signature.
func Parse(token string) (Payload, []byte, []byte, error) { return license.Parse(token) }

// Verify checks the kid, the signature over payload and the installation.
func Verify(p Payload, payload, sig []byte, keys map[string]ed25519.PublicKey, installID string) error {
	return license.Verify(p, payload, sig, keys, installID)
}

// Sign issues a token for p with an Ed25519 signer, such as a KMS key.
func Sign(p Payload, s crypto.Signer) (string, error) { return license.Sign(p, s) }

// StateAt dates p at now; a nil p means no license.
func StateAt(p *Payload, now time.Time) State { return license.StateAt(p, now) }

// IssuerKeys returns a deep copy of the production issuer keys of this build,
// by kid: changing the map or a key's bytes changes no key the core trusts.
func IssuerKeys() map[string]ed25519.PublicKey {
	keys := make(map[string]ed25519.PublicKey, len(license.IssuerKeys))
	for kid, pub := range license.IssuerKeys {
		keys[kid] = slices.Clone(pub)
	}
	return keys
}
