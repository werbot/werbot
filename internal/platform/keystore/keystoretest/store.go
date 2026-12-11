// Package keystoretest is an in-memory key store for tests: P-256 keys,
// counters of store calls and switches for failures.
package keystoretest

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Store keeps its keys in memory. Set Err, Mismatch and Delay between calls.
type Store struct {
	Name     string        // Kind
	Err      error         // returned by Create, Signer and Sign when set
	Mismatch bool          // Create returns the public key of another key
	Delay    time.Duration // each Sign sleeps this long first
	Signs    atomic.Int64  // Sign calls past Delay
	Resolves atomic.Int64  // Signer calls

	mu   sync.Mutex
	keys map[string]*ecdsa.PrivateKey // by ref
}

// New returns an empty store of kind.
func New(kind string) *Store { return &Store{Name: kind, keys: map[string]*ecdsa.PrivateKey{}} }

// Kind is Name.
func (s *Store) Kind() string { return s.Name }

// Create makes a P-256 key; its ref is 8 random bytes in hex.
func (s *Store) Create(_ context.Context, _ uuid.UUID, _ string) (string, crypto.PublicKey, error) {
	if s.Err != nil {
		return "", nil, s.Err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", nil, err
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	ref := hex.EncodeToString(b)
	s.mu.Lock()
	s.keys[ref] = key
	s.mu.Unlock()
	if s.Mismatch {
		other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		return ref, other.Public(), err
	}
	return ref, key.Public(), nil
}

// Signer returns the signer of ref.
func (s *Store) Signer(_ context.Context, _ uuid.UUID, ref string) (crypto.Signer, error) {
	s.Resolves.Add(1)
	if s.Err != nil {
		return nil, s.Err
	}
	s.mu.Lock()
	key, ok := s.keys[ref]
	s.mu.Unlock()
	if !ok {
		return nil, errors.New("no such key")
	}
	return signer{s: s, key: key}, nil
}

// signer signs with key through its store's switches.
type signer struct {
	s   *Store
	key *ecdsa.PrivateKey
}

func (k signer) Public() crypto.PublicKey { return k.key.Public() }

func (k signer) Sign(r io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	err := k.s.Err
	time.Sleep(k.s.Delay)
	k.s.Signs.Add(1)
	if err != nil {
		return nil, err
	}
	return k.key.Sign(r, digest, opts)
}
