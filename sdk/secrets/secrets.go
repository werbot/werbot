// Package secrets is the public contract for external secret stores: credential
// references, the store description a provider receives, and the provider registry.
package secrets

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// Refusal sentinels. Their texts are shown to users when a session is refused,
// so wrapped errors must never carry secret values or login material.
var (
	ErrUnavailable = errors.New("credential store unavailable")
	ErrNotFound    = errors.New("credential reference not found")
)

// Time bounds of a provider call: FetchTimeout for one Fetch, FetchBatch or
// Ping (logins and reads included), RefetchTimeout for one Refetch, which may
// wait for a rotation to finish.
const (
	FetchTimeout   = 5 * time.Second
	RefetchTimeout = 15 * time.Second
)

// Store describes one secret store. It holds no secret: login material comes from Auth.
type Store struct {
	ID         uuid.UUID
	Name       string
	Kind       string
	Address    string
	Namespace  string
	CAPEM      string
	KVMounts   map[string]int // mount -> KV version (1 or 2)
	AuthMethod string
	AuthConfig map[string]string
}

// Auth returns the login material for store.AuthMethod (a workload JWT, an
// AppRole secret_id, a Vault token or a service account token) and its lifetime.
// The material is a secret: never log it, wrap it into errors or keep it beyond the login.
// An Auth may also implement Dialer and WorkloadIdentity.
type Auth interface {
	Login(ctx context.Context, store Store) (material string, ttl time.Duration, err error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// Provider reads one secret value from a store of its Kind. Fetch returns errors
// wrapping ErrUnavailable or ErrNotFound and never caches the value.
type Provider interface {
	Kind() string
	Fetch(ctx context.Context, store Store, ref Ref, auth Auth) ([]byte, error)
}

// Material is what a login method needs from the gateway.
type Material string

// The login materials: a workload JWT, a secret stored with the store, the
// gateway pod's service account token, or a workload client certificate.
const (
	MaterialJWT     Material = "jwt"
	MaterialSecret  Material = "secret"
	MaterialSAToken Material = "sa_token"
	MaterialCert    Material = "cert"
)

// Describer is the optional part of a Provider that offers its kind through
// the API: the reference scheme, the license feature ("" for a core kind),
// the login methods with their material, and the rules of a store and of a
// reference. ValidateStore returns the store with its defaults filled in.
// The errors of ValidateStore and ValidateRef are refusal texts shown to
// users; they never carry a secret. A provider without Describer registers
// and fetches as before, but LookupScheme and Kinds never return it.
type Describer interface {
	Scheme() string
	Feature() sdk.Feature
	AuthMethods() map[string]Material
	ValidateStore(store Store) (Store, error)
	ValidateRef(store Store, ref Ref) error
}

// RetryHint describes why a value is read again: Rejected is the value the
// target refused. It is a secret: never log it or keep it.
type RetryHint struct {
	Rejected []byte
}

// Retryable is the optional part of a Provider that reads a value again after
// the target refused it, following a rotation of the store (within
// RefetchTimeout). It returns errors like Fetch. The caller never refetches a
// pinned reference and refetches at most once per session.
type Retryable interface {
	Refetch(ctx context.Context, store Store, ref Ref, auth Auth, hint RetryHint) ([]byte, error)
}

// Result is the outcome of one reference of a batch: a value or an error
// wrapping ErrUnavailable or ErrNotFound.
type Result struct {
	Value []byte
	Err   error
}

// BatchFetcher is the optional part of a Provider that reads several
// references of one store at once. It returns one Result per reference, in order.
type BatchFetcher interface {
	FetchBatch(ctx context.Context, store Store, refs []Ref, auth Auth) []Result
}
