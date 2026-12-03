// Package secrets is the public contract for external secret stores: credential
// references, the store description a provider receives, and the provider registry.
package secrets

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Refusal sentinels. Their texts are shown to users when a session is refused,
// so wrapped errors must never carry secret values or login material.
var (
	ErrUnavailable = errors.New("credential store unavailable")
	ErrNotFound    = errors.New("credential reference not found")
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
type Auth interface {
	Login(ctx context.Context, store Store) (material string, ttl time.Duration, err error)
}

// Provider reads one secret value from a store of its Kind. Fetch returns errors
// wrapping ErrUnavailable or ErrNotFound and never caches the value.
type Provider interface {
	Kind() string
	Fetch(ctx context.Context, store Store, ref Ref, auth Auth) ([]byte, error)
}

var (
	mu        sync.RWMutex
	providers = map[string]Provider{}
)

// Register adds p to the registry, normally from an init func. It panics on a
// nil provider, an empty Kind or a Kind that is already registered.
func Register(p Provider) {
	if p == nil {
		panic("secrets: nil provider")
	}
	kind := p.Kind()
	if kind == "" {
		panic("secrets: provider with empty kind")
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := providers[kind]; ok {
		panic(`secrets: provider "` + kind + `" already registered`)
	}
	providers[kind] = p
}

// Lookup returns the provider registered for kind.
func Lookup(kind string) (Provider, bool) {
	mu.RLock()
	defer mu.RUnlock()
	p, ok := providers[kind]
	return p, ok
}
