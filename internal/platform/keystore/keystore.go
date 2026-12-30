// Package keystore is the registry of the key store kinds the modules add
// (sdk.KeyStore): it creates P-256 keys after a self-check and signs through
// lazy signers that check the grant on every call, bound the time and record
// metrics. Signatures are never cached.
package keystore

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// SignTimeout bounds the grant, the resolution and the signature of one Sign, and
// each of Create's store call and self-check (sdk.KeySignTimeout).
const SignTimeout = 5 * time.Second

// ErrUnavailable is every failure to sign with a key store key: the kind is
// not registered or not enforced, the store failed or timed out.
var ErrUnavailable = errors.New("key store unavailable")

// Store is sdk.KeyStore without Feature: the registry takes the grant apart.
type Store interface {
	Kind() string
	Create(ctx context.Context, orgID uuid.UUID, name string) (keyRef string, pub crypto.PublicKey, err error)
	Signer(ctx context.Context, orgID uuid.UUID, keyRef string) (crypto.Signer, error)
}

// Grants answer the two grants of a store's feature when asked.
type Grants struct {
	Org     func(ctx context.Context, orgID uuid.UUID) (enforce, configure bool) // of an organization: license and plan
	License func() (enforce, configure bool)                                     // of the installation
}

// Owner is whose key a store key is: it chooses the grant that decides.
type Owner uint8

const (
	// OrgKey is a key of the organization of the store: its grant decides.
	OrgKey Owner = iota
	// ServerKey is a key of the server in the store of an organization. It
	// serves the whole installation, so the license decides, not the plan of
	// the organization that holds it.
	ServerKey
)

// of is the grant of a key of owner in the store of orgID.
func (g Grants) of(ctx context.Context, orgID uuid.UUID, owner Owner) (enforce, configure bool) {
	if owner == ServerKey {
		return g.License()
	}
	return g.Org(ctx, orgID)
}

// ownerOf is the owner a caller named, OrgKey by default.
func ownerOf(owner []Owner) Owner {
	if slices.Contains(owner, ServerKey) {
		return ServerKey
	}
	return OrgKey
}

// kindName is a valid key store kind.
var kindName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// selfCheckDigest is what Create signs with a new key.
var selfCheckDigest = sha256.Sum256([]byte("werbot key store self-check"))

// Registry holds the key store kinds and the store signers resolved so far.
type Registry struct {
	m       *metrics.Registry
	mu      sync.RWMutex
	kinds   map[string]entry
	signers sync.Map // signerKey → crypto.Signer of the store
}

// entry is one registered kind.
type entry struct {
	store   Store
	grants  Grants
	seconds *metrics.Histogram
	errors  *metrics.Counter
}

// signerKey names one key of one organization's store.
type signerKey struct {
	kind string
	org  uuid.UUID
	ref  string
}

// NewRegistry returns an empty registry whose signers report to m.
func NewRegistry(m *metrics.Registry) *Registry {
	return &Registry{m: m, kinds: map[string]entry{}}
}

// Add registers s under the grants g. It refuses an invalid kind and a kind
// already added.
func (r *Registry) Add(s Store, g Grants) error {
	kind := s.Kind()
	if !kindName.MatchString(kind) {
		return fmt.Errorf("sdk: invalid key store kind %q", kind)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.kinds[kind]; ok {
		return fmt.Errorf("sdk: key store %q already registered", kind)
	}
	r.kinds[kind] = entry{store: s, grants: g, seconds: signSeconds(r.m, kind), errors: signErrors(r.m, kind)}
	return nil
}

// Kinds returns the registered kinds in order.
func (r *Registry) Kinds() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Sorted(maps.Keys(r.kinds))
}

func (r *Registry) lookup(kind string) (entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.kinds[kind]
	return e, ok
}

// Create makes the P-256 key name in orgID's store of kind, signs with it
// once and checks the signature. It calls no store unless kind is
// registered, enforced and configurable for the owner of the key.
func (r *Registry) Create(ctx context.Context, kind string, orgID uuid.UUID, name string, owner ...Owner) (ref string, pub *ecdsa.PublicKey, err error) {
	e, ok := r.lookup(kind)
	if !ok {
		return "", nil, fmt.Errorf("unknown key store %q: %w", kind, apperr.ErrInvalidArgument)
	}
	switch enforce, configure := e.grants.of(ctx, orgID, ownerOf(owner)); {
	case !enforce:
		return "", nil, fmt.Errorf("feature not licensed: %w", apperr.ErrPermissionDenied)
	case !configure:
		return "", nil, fmt.Errorf("license expired: %w", apperr.ErrFailedPrecondition)
	}
	cctx, cancel := context.WithTimeout(ctx, SignTimeout)
	defer cancel()
	ref, key, err := e.store.Create(cctx, orgID, name)
	if err != nil {
		return "", nil, unavailable(kind, err)
	}
	pub, ok = key.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		orphaned(kind, orgID, ref)
		return "", nil, fmt.Errorf("key store returned a non-P-256 key: %w", apperr.ErrInvalidArgument)
	}
	if err := selfCheck(ctx, e.store, orgID, ref, pub); err != nil {
		orphaned(kind, orgID, ref)
		return "", nil, err
	}
	return ref, pub, nil
}

// orphaned logs the key ref of orgID that the store of kind made but Create
// refused: it stays in the store and is never deleted automatically.
func orphaned(kind string, orgID uuid.UUID, ref string) {
	slog.Warn("orphaned key store key", "kind", kind, "org_id", orgID, "ref", ref)
}

// selfCheck signs selfCheckDigest with ref and verifies it with pub.
func selfCheck(ctx context.Context, s Store, orgID uuid.UUID, ref string, pub *ecdsa.PublicKey) error {
	ctx, cancel := context.WithTimeout(ctx, SignTimeout)
	defer cancel()
	signer, err := s.Signer(ctx, orgID, ref)
	if err != nil {
		return unavailable(s.Kind(), err)
	}
	sig, err := signWithin(ctx, signer, rand.Reader, selfCheckDigest[:], crypto.SHA256)
	if err != nil {
		return unavailable(s.Kind(), err)
	}
	if !ecdsa.VerifyASN1(pub, selfCheckDigest[:], sig) {
		return fmt.Errorf("key store self-check failed: %w", apperr.ErrInvalidArgument)
	}
	return nil
}

// unavailable is err of a store of kind as ErrUnavailable.
func unavailable(kind string, err error) error {
	return fmt.Errorf("%w: %s: %v", ErrUnavailable, kind, err)
}

// signWithin is s.Sign, given up when ctx ends: an abandoned call ends on its
// own (sdk.KeySignTimeout). A panic of s is an error.
// ponytail: a store that hangs past KeySignTimeout keeps one goroutine per
// timed-out Sign until it returns (no in-flight cap); the bound is the
// provider honouring sdk.KeySignTimeout. Add a per-kind cap if one cannot.
func signWithin(ctx context.Context, s crypto.Signer, rand io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	type result struct {
		sig []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- result{err: errors.New("signer panicked")}
			}
		}()
		sig, err := s.Sign(rand, digest, opts)
		done <- result{sig, err}
	}()
	select {
	case res := <-done:
		return res.sig, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Signer returns the signer of ref in orgID's store of kind with public key
// pub. It calls no store until Sign, which signs only while kind is
// registered and enforced for the owner of the key, and returns
// ErrUnavailable on any failure.
func (r *Registry) Signer(kind string, orgID uuid.UUID, ref string, pub *ecdsa.PublicKey, owner ...Owner) crypto.Signer {
	return &signer{r: r, key: signerKey{kind: kind, org: orgID, ref: ref}, owner: ownerOf(owner), pub: pub}
}

// Name is the name of a new key for purpose: werbot-<purpose>-<UTC time>.
func Name(purpose string, now time.Time) string {
	return "werbot-" + purpose + "-" + now.UTC().Format("20060102t150405")
}

// signer is the lazy signer of one key; the store signer it resolves is
// kept in the registry until it fails.
type signer struct {
	r     *Registry
	key   signerKey
	owner Owner
	pub   *ecdsa.PublicKey
}

func (s *signer) Public() crypto.PublicKey { return s.pub }

func (s *signer) Sign(rand io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), SignTimeout)
	defer cancel()
	e, ok := s.r.lookup(s.key.kind)
	if !ok || !s.enforced(ctx, e) {
		signErrors(s.r.m, s.key.kind).Inc()
		return nil, fmt.Errorf("%w: %s not licensed", ErrUnavailable, s.key.kind)
	}
	start := time.Now()
	sig, err := s.sign(ctx, e.store, rand, digest, opts)
	if err != nil {
		s.r.signers.Delete(s.key)
		e.errors.Inc()
		return nil, unavailable(s.key.kind, err)
	}
	e.seconds.Observe(time.Since(start).Seconds())
	return sig, nil
}

func (s *signer) enforced(ctx context.Context, e entry) bool {
	enforce, _ := e.grants.of(ctx, s.key.org, s.owner)
	return enforce
}

// sign resolves the store signer, once per key, and signs within ctx.
func (s *signer) sign(ctx context.Context, st Store, rand io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	inner, ok := s.r.signers.Load(s.key)
	if !ok {
		resolved, err := st.Signer(ctx, s.key.org, s.key.ref)
		if err != nil {
			return nil, err
		}
		s.r.signers.Store(s.key, resolved)
		inner = resolved
	}
	return signWithin(ctx, inner.(crypto.Signer), rand, digest, opts)
}
