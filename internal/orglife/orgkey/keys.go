// Package orgkey holds the data key of each organization: 32 random bytes,
// stored in org_key wrapped with the installation key (secretbox).
//
// A missing key and one that cannot be read, unwrapped or matched with its
// organization are errors. They never lead to plain text, to another key or to
// a new key in place of a stored one: only Seal and AEAD create a key, and only
// for an organization that has none.
//
// Many callers seal and open inside a transaction of their own. Keys therefore
// reads and writes org_key on its own connections, never on one of the shared
// pool: callers that hold every shared connection still get their keys. A
// created key is committed before Seal or AEAD returns, so a rollback of the
// caller does not take it away.
//
// Never call Seal or AEAD in a transaction that inserts the organization or
// holds its row FOR UPDATE: the new key refers to that row and would wait for
// the caller. The wait ends with an error (see waitLimit).
package orgkey

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/secretbox"
)

// KeyIDPrefix starts the key id of every value sealed with an organization
// key; an id without it names an installation key.
const KeyIDPrefix = "org:"

// Purposes of AEAD. They are part of the derived key and never change.
const (
	PurposeRecording = "recording" // id: the session
	PurposeExport    = "export"    // id: the export
)

const (
	keyLen   = 32
	maxConns = 2
	// waitLimit is the longest a caller waits for a key that is not cached: for
	// a connection and for the database. The caller then gets an error that is
	// context.DeadlineExceeded, never ErrNoKey.
	waitLimit = 5 * time.Second
	// statementTimeout ends a statement in the server before waitLimit, so that
	// one that waits for a lock does not outlive its connection.
	statementTimeout = "3s"
	// idleTimeout ends a transaction whose replica vanished: until then nobody
	// could create the key it was creating.
	idleTimeout = "5s"
)

// ErrNoKey means that the organization has no key.
var ErrNoKey = errors.New("orgkey: organization key not found")

// Keys seals and opens with the keys of organizations. A cached key costs no
// query. A stored key never changes, so a cached one is never wrong; it is
// forgotten only because a key can be destroyed.
//
// ponytail: no eviction, one entry per organization; add an LRU if an
// installation gets organizations by the hundred thousand.
type Keys struct {
	box  *secretbox.Box
	pool *pgxpool.Pool

	mu sync.RWMutex // guards the fields below and the key of every entry
	// An entry is never removed: a load in progress holds on to it. Whoever adds
	// an eviction changes fetch first.
	entries map[uuid.UUID]*entry
	forgets uint64 // counts Forget and ForgetAll
}

// entry is what is kept for one organization.
type entry struct {
	slot chan struct{} // holds one token while the organization uses a connection
	key  *orgKey       // nil: not cached
}

// orgKey is the unwrapped key of one organization.
type orgKey struct {
	secret []byte
	box    *secretbox.Box // seals with secret
}

func newOrgKey(secret []byte) (*orgKey, error) {
	box, err := secretbox.New(secret, nil)
	if err != nil {
		return nil, err
	}
	return &orgKey{secret: secret, box: box}, nil
}

// New returns Keys with a pool of its own, made like pool with at most two
// connections. box holds the installation keys. Close ends the pool.
func New(ctx context.Context, pool *pgxpool.Pool, box *secretbox.Box) (*Keys, error) {
	cfg := pool.Config()
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = maxConns, 0, 0
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = statementTimeout
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = idleTimeout
	own, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("orgkey: create pool: %w", err)
	}
	return &Keys{box: box, pool: own, entries: map[uuid.UUID]*entry{}}, nil
}

// Close closes the pool of k.
func (k *Keys) Close() { k.pool.Close() }

// Pool returns the pool of k, for other short reads that must not wait for the
// shared one. Do not ask k for a key while holding one of its connections.
func (k *Keys) Pool() *pgxpool.Pool { return k.pool }

// Seal encrypts plaintext with the key of orgID, creating the key when the
// organization has none. keyID goes with the ciphertext to Open.
func (k *Keys) Seal(ctx context.Context, orgID uuid.UUID, plaintext []byte) (ciphertext []byte, keyID string, err error) {
	key, err := k.key(ctx, orgID, true)
	if err != nil {
		return nil, "", err
	}
	ciphertext, id, err := key.box.Seal(plaintext)
	if err != nil {
		return nil, "", err
	}
	return ciphertext, KeyIDPrefix + id, nil
}

// Open decrypts a value of orgID, sealed by Seal or with an installation key.
// It never creates a key: an organization without one is ErrNoKey, a value of
// another key secretbox.ErrUnknownKey.
func (k *Keys) Open(ctx context.Context, orgID uuid.UUID, ciphertext []byte, keyID string) ([]byte, error) {
	id, ok := strings.CutPrefix(keyID, KeyIDPrefix)
	if !ok {
		return k.box.Open(ciphertext, keyID)
	}
	key, err := k.key(ctx, orgID, false)
	if err != nil {
		return nil, err
	}
	return key.box.Open(ciphertext, id)
}

// AEAD returns AES-256-GCM with the key derived for purpose and id from the key
// of orgID, creating that one when the organization has none. It is for
// writing; readers take OpenAEAD.
//
// keyID names the key of orgID, as Seal does. Store it with what the AEAD
// seals: a reader that gets another one from OpenAEAD has another key, and
// what does not open with it was not changed.
//
// It makes its own random nonce: pass nil as nonce to Seal and Open. The output
// of Seal is nonce(12) || sealed, the input of Open. Seal at most 2^32 messages
// per id. Never log the AEAD: it holds the derived key.
func (k *Keys) AEAD(ctx context.Context, orgID uuid.UUID, purpose string, id uuid.UUID) (a cipher.AEAD, keyID string, err error) {
	return k.aead(ctx, orgID, purpose, id, true)
}

// OpenAEAD is AEAD for reading, with the same nonce rule: it never creates a
// key, an organization without one is ErrNoKey.
func (k *Keys) OpenAEAD(ctx context.Context, orgID uuid.UUID, purpose string, id uuid.UUID) (a cipher.AEAD, keyID string, err error) {
	return k.aead(ctx, orgID, purpose, id, false)
}

func (k *Keys) aead(ctx context.Context, orgID uuid.UUID, purpose string, id uuid.UUID, create bool) (a cipher.AEAD, keyID string, err error) {
	key, err := k.key(ctx, orgID, create)
	if err != nil {
		return nil, "", err
	}
	derived, err := hkdf.Key(sha256.New, key.secret, nil, "werbot/"+purpose+"/v1/"+id.String(), keyLen)
	if err != nil {
		return nil, "", fmt.Errorf("orgkey: derive: %w", err)
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, "", fmt.Errorf("orgkey: %w", err)
	}
	if a, err = cipher.NewGCMWithRandomNonce(block); err != nil {
		return nil, "", fmt.Errorf("orgkey: %w", err)
	}
	return a, KeyIDPrefix + key.box.KeyID(), nil
}

// Check is nil when the key of orgID can be used, else the error that Open would
// return for a value sealed with it. It creates no key.
func (k *Keys) Check(ctx context.Context, orgID uuid.UUID) error {
	_, err := k.key(ctx, orgID, false)
	return err
}

// Forget drops the cached key of orgID, after the stored one was destroyed.
func (k *Keys) Forget(orgID uuid.UUID) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.forgets++
	if e := k.entries[orgID]; e != nil {
		e.key = nil
	}
}

// ForgetAll drops every cached key, when a Forget may have been missed.
func (k *Keys) ForgetAll() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.forgets++
	for _, e := range k.entries {
		e.key = nil
	}
}

// key returns the key of orgID from the cache or the database.
func (k *Keys) key(ctx context.Context, orgID uuid.UUID, create bool) (*orgKey, error) {
	if key := k.cached(orgID); key != nil {
		return key, nil
	}
	key, err := k.load(ctx, orgID, create)
	if err != nil {
		return nil, fmt.Errorf("organization %s: %w", orgID, err)
	}
	return key, nil
}

func (k *Keys) cached(orgID uuid.UUID) *orgKey {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if e := k.entries[orgID]; e != nil {
		return e.key
	}
	return nil
}

// entry returns the entry of orgID, a new one when there is none.
func (k *Keys) entry(orgID uuid.UUID) *entry {
	k.mu.Lock()
	defer k.mu.Unlock()
	e := k.entries[orgID]
	if e == nil {
		e = &entry{slot: make(chan struct{}, 1)}
		k.entries[orgID] = e
	}
	return e
}
