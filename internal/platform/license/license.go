// Package license parses, verifies and dates offline Werbot Enterprise
// licenses: base64url(payload) "." base64url(ed25519(payload)).
package license

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Payload is the signed body of a license.
type Payload struct {
	V         int       `json:"v"`
	ID        string    `json:"id"`
	KID       string    `json:"kid"`
	Customer  string    `json:"customer"`
	Aud       string    `json:"aud"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Features  []string  `json:"features"`
	Limits    Limits    `json:"limits"`
}

// Limits caps active people and agents; 0 means no limit.
type Limits struct {
	ActiveUsers  int `json:"active_users"`
	ActiveAgents int `json:"active_agents"`
}

// Status is the lifecycle state of the installed license at a moment.
type Status string

// Statuses in lifecycle order.
const (
	StatusNone    Status = "none"
	StatusValid   Status = "valid"
	StatusWarning Status = "warning"
	StatusGrace   Status = "grace"
	StatusExpired Status = "expired"
)

const (
	// WarnBefore is how long before expiry the license turns to warning.
	WarnBefore = 30 * 24 * time.Hour
	// Grace is how long after expiry the license keeps configuration.
	Grace = 14 * 24 * time.Hour
	// MaxTokenBytes bounds a token after trimming surrounding whitespace.
	MaxTokenBytes = 16 << 10

	maxIDBytes  = 128
	maxFeatures = 64
)

// Errors returned by Parse and Verify; ErrExpired is for callers that refuse
// a license already past expires_at.
var (
	ErrMalformed         = errors.New("license: malformed")
	ErrUnknownKey        = errors.New("license: unknown key")
	ErrBadSignature      = errors.New("license: bad signature")
	ErrWrongInstallation = errors.New("license: wrong installation")
	ErrExpired           = errors.New("license: expired")
)

var (
	enc        = base64.RawURLEncoding
	featureKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// Parse splits a token and checks its shape. It returns the decoded payload,
// the exact payload bytes the signature covers and the signature. It does not
// verify the signature: call Verify.
func Parse(token string) (Payload, []byte, []byte, error) {
	token = strings.TrimSpace(token)
	if len(token) > MaxTokenBytes || strings.Count(token, ".") != 1 {
		return Payload{}, nil, nil, ErrMalformed
	}
	rawPayload, rawSig, _ := strings.Cut(token, ".")
	payload, err := enc.DecodeString(rawPayload)
	if err != nil {
		return Payload{}, nil, nil, ErrMalformed
	}
	sig, err := enc.DecodeString(rawSig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Payload{}, nil, nil, ErrMalformed
	}
	p, err := decode(payload)
	if err != nil {
		return Payload{}, nil, nil, err
	}
	return p, payload, sig, nil
}

// decode reads exactly one JSON object with known fields and checks it.
func decode(payload []byte) (Payload, error) {
	var p Payload
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil {
		return Payload{}, ErrMalformed
	}
	if _, err := dec.Token(); err != io.EOF {
		return Payload{}, ErrMalformed
	}
	if !valid(p) {
		return Payload{}, ErrMalformed
	}
	return p, nil
}

func valid(p Payload) bool {
	return p.V == 1 &&
		p.ID != "" && len(p.ID) <= maxIDBytes &&
		p.KID != "" && p.Aud != "" &&
		p.ExpiresAt.After(p.IssuedAt) &&
		p.Limits.ActiveUsers >= 0 && p.Limits.ActiveAgents >= 0 &&
		validFeatures(p.Features)
}

// validFeatures accepts up to 64 well-formed keys, including keys this
// version does not know yet.
func validFeatures(features []string) bool {
	if len(features) > maxFeatures {
		return false
	}
	for _, f := range features {
		if !featureKey.MatchString(f) {
			return false
		}
	}
	return true
}

// Verify checks, in order, that the kid names a trusted key, that the
// signature covers the payload bytes and that the license is issued to this
// installation.
func Verify(p Payload, payload, sig []byte, keys map[string]ed25519.PublicKey, installID string) error {
	pub, ok := keys[p.KID]
	if !ok || len(pub) != ed25519.PublicKeySize {
		return ErrUnknownKey
	}
	if !ed25519.Verify(pub, payload, sig) {
		return ErrBadSignature
	}
	if p.Aud != installID {
		return ErrWrongInstallation
	}
	return nil
}

// Sign issues a token for p with an Ed25519 signer: an ed25519.PrivateKey
// or a key held elsewhere, such as a KMS. It signs p exactly as given,
// without checks, and returns no token unless the signature verifies under
// the signer's public key and the token fits MaxTokenBytes.
func Sign(p Payload, s crypto.Signer) (string, error) {
	if priv, ok := s.(ed25519.PrivateKey); s == nil || ok && len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("license: bad private key")
	}
	pub, ok := s.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return "", errors.New("license: signer is not ed25519")
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	sig, err := s.Sign(nil, payload, crypto.Hash(0))
	if err != nil {
		return "", err
	}
	if !ed25519.Verify(pub, payload, sig) { // also false unless sig is 64 bytes
		return "", errors.New("license: signer returned an invalid signature")
	}
	token := enc.EncodeToString(payload) + "." + enc.EncodeToString(sig)
	if len(token) > MaxTokenBytes {
		return "", ErrMalformed
	}
	return token, nil
}

// State is a license and its status at a moment.
type State struct {
	Status  Status
	Payload Payload
}

// StateAt dates p at now; a nil p means no license.
func StateAt(p *Payload, now time.Time) State {
	if p == nil {
		return State{Status: StatusNone}
	}
	s := State{Status: StatusExpired, Payload: *p}
	switch e := p.ExpiresAt; {
	case now.Before(e.Add(-WarnBefore)):
		s.Status = StatusValid
	case now.Before(e):
		s.Status = StatusWarning
	case now.Before(e.Add(Grace)):
		s.Status = StatusGrace
	}
	return s
}

// Grant reports whether feature runs (enforce: licensed, any status but none)
// and whether its configuration may change (configure: enforce and not expired).
func (s State) Grant(feature string) (enforce, configure bool) {
	enforce = s.Status != StatusNone && slices.Contains(s.Payload.Features, feature)
	return enforce, enforce && s.Status != StatusExpired
}
