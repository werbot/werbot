// Package secrets resolves vault:// credential references on the gateway: it
// keeps the secret stores of the pool's snapshot, hands the registered
// provider of each store one login source per gateway, and reports every
// fetch for the secret.fetch audit. Values are never cached.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/secrets"
)

// maxValue caps a resolved value, as SetCredentialRequest.value caps a stored one.
const maxValue = 65536

// Control asks the server for the login material of a store offered to the
// gateway's pool. The material is a secret: never log it or wrap it into errors.
type Control interface {
	IssueWorkloadJWT(ctx context.Context, storeID uuid.UUID) (jwt string, expiresAt time.Time, err error)
	GetSecretStoreAuth(ctx context.Context, storeID uuid.UUID) (string, error)
}

// Fetch is one resolved reference, without the value, for the secret.fetch
// audit (gatewayv1.SecretFetch) and end.json. Error is "" for a fetched value,
// else the refusal text. Store is "" only for a reference that does not parse.
type Fetch struct {
	Store   string `json:"store"`
	Mount   string `json:"mount"`
	Path    string `json:"path"`
	Version int    `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

// pinger and forgetter are the optional parts of a provider.
type (
	pinger interface {
		Ping(ctx context.Context, store secrets.Store, auth secrets.Auth) error
	}
	forgetter interface{ Forget(storeID uuid.UUID) }
)

// Resolver resolves references against the stores of the latest snapshot.
type Resolver struct {
	auth                *hostAuth // one per gateway: providers keep the first Auth's dialer
	ok, unavail, absent *metrics.Counter

	mu        sync.RWMutex
	stores    map[string]secrets.Store // by name
	ids       map[uuid.UUID]struct{}   // ids of stores
	resources map[uuid.UUID][]string   // resource -> store names, ascending
}

// New returns a resolver without stores. Providers dial store addresses
// through dial (the gateway's guarded dialer); podToken allows the kubernetes
// method to read the pod's service account token.
func New(ctl Control, dial func(ctx context.Context, network, addr string) (net.Conn, error), podToken bool, reg *metrics.Registry) *Resolver {
	if dial == nil {
		panic("secrets: nil dial")
	}
	const help = "Credential reference fetches by result."
	const name = "werbot_gateway_secret_fetches_total"
	return &Resolver{
		auth:    &hostAuth{ctl: ctl, dial: dial, podToken: podToken},
		ok:      reg.Counter(name, help, "result", "ok"),
		unavail: reg.Counter(name, help, "result", "unavailable"),
		absent:  reg.Counter(name, help, "result", "not_found"),
	}
}

// Update replaces the stores with those of a snapshot. A store that left the
// snapshot (by id: a rename keeps the token) is forgotten by its provider
// (token and client dropped). A store whose id does not parse is left out.
// Call it from a single goroutine (the tunnel's snapshot apply path).
func (r *Resolver) Update(snap []*gatewayv1.SecretStore) {
	stores := make(map[string]secrets.Store, len(snap))
	ids := make(map[uuid.UUID]struct{}, len(snap))
	resources := map[uuid.UUID][]string{}
	for _, s := range snap {
		st, err := storeOf(s)
		if err != nil {
			continue
		}
		stores[st.Name] = st
		ids[st.ID] = struct{}{}
		for _, id := range s.GetResourceIds() {
			if rid, err := uuid.Parse(id); err == nil {
				resources[rid] = append(resources[rid], st.Name)
			}
		}
	}
	for _, names := range resources {
		slices.Sort(names)
	}
	r.mu.Lock()
	old := r.stores
	r.stores, r.ids, r.resources = stores, ids, resources
	r.mu.Unlock()
	for _, st := range old {
		if _, ok := ids[st.ID]; !ok {
			forget(st)
		}
	}
}

// settle runs after a provider call on st: when a snapshot removed st
// meanwhile, the provider may have rebuilt the entry (token, watcher) that
// Update already forgot, so it is forgotten again.
func (r *Resolver) settle(st secrets.Store) {
	r.mu.RLock()
	_, ok := r.ids[st.ID]
	r.mu.RUnlock()
	if !ok {
		forget(st)
	}
}

// forget drops what the provider of st keeps for it, if it keeps anything.
func forget(st secrets.Store) {
	p, _ := secrets.Lookup(st.Kind)
	if f, ok := p.(forgetter); ok {
		f.Forget(st.ID)
	}
}

func storeOf(s *gatewayv1.SecretStore) (secrets.Store, error) {
	id, err := uuid.Parse(s.GetId())
	if err != nil {
		return secrets.Store{}, err
	}
	mounts := make(map[string]int, len(s.GetKvMounts()))
	for m, v := range s.GetKvMounts() {
		mounts[m] = int(v)
	}
	return secrets.Store{
		ID: id, Name: s.GetName(), Kind: s.GetKind(), Address: s.GetAddress(),
		Namespace: s.GetNamespace(), CAPEM: s.GetCaPem(), KVMounts: mounts,
		AuthMethod: s.GetAuthMethod(), AuthConfig: maps.Clone(s.GetAuthConfig()),
	}, nil
}

// Resolve reads the value ref points at; the provider bounds the time. A
// value check refuses (nil: none) is not found; the check's error text is
// never passed on. The error wraps secrets.ErrUnavailable or
// secrets.ErrNotFound. Fetch describes the attempt for the audit, also on error.
func (r *Resolver) Resolve(ctx context.Context, ref string, check func([]byte) error) ([]byte, Fetch, error) {
	v, f, err := r.resolve(ctx, ref, check)
	switch {
	case err == nil:
		r.ok.Inc()
		return v, f, nil
	case errors.Is(err, secrets.ErrNotFound):
		r.absent.Inc()
		f.Error = secrets.ErrNotFound.Error()
	default:
		r.unavail.Inc()
		f.Error = secrets.ErrUnavailable.Error()
		if !errors.Is(err, secrets.ErrUnavailable) {
			err = secrets.ErrUnavailable // never pass on an error of unknown content
		}
	}
	return nil, f, err
}

func (r *Resolver) resolve(ctx context.Context, s string, check func([]byte) error) ([]byte, Fetch, error) {
	ref, err := secrets.ParseRef(s)
	if err != nil {
		return nil, Fetch{}, err
	}
	f := Fetch{Store: ref.Store, Mount: ref.Mount, Path: ref.Path, Version: ref.Version}
	st, p, err := r.provider(ref.Store, secrets.ErrNotFound)
	if err != nil {
		return nil, f, err
	}
	defer r.settle(st)
	v, err := p.Fetch(ctx, st, ref, r.auth)
	if err != nil {
		return nil, f, err
	}
	if len(v) == 0 || len(v) > maxValue {
		clear(v)
		return nil, f, fmt.Errorf("%w: value is empty or over %d bytes", secrets.ErrNotFound, maxValue)
	}
	if check != nil && check(v) != nil {
		clear(v)
		return nil, f, fmt.Errorf("%w: value refused by its check", secrets.ErrNotFound)
	}
	return v, f, nil
}

// provider returns the store named name and its provider; a store missing
// from the snapshot is missing, a kind without a provider is unavailable.
func (r *Resolver) provider(name string, missing error) (secrets.Store, secrets.Provider, error) {
	r.mu.RLock()
	st, ok := r.stores[name]
	r.mu.RUnlock()
	if !ok {
		return st, nil, fmt.Errorf("%w: no secret store %q", missing, name)
	}
	p, ok := secrets.Lookup(st.Kind)
	if !ok {
		return st, nil, fmt.Errorf("%w: no provider for kind %q", secrets.ErrUnavailable, st.Kind)
	}
	return st, p, nil
}

// StoresOf returns the names of the stores the resource's references use.
func (r *Resolver) StoresOf(resourceID uuid.UUID) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.resources[resourceID])
}

// Ping checks that the store answers and its login works, without reading a
// value. A provider without Ping passes. Every failure wraps
// secrets.ErrUnavailable, whatever the provider returned.
func (r *Resolver) Ping(ctx context.Context, store string) error {
	st, p, err := r.provider(store, secrets.ErrUnavailable)
	if err != nil {
		return err
	}
	pg, ok := p.(pinger)
	if !ok {
		return nil
	}
	defer r.settle(st)
	if err := pg.Ping(ctx, st, r.auth); err != nil {
		return fmt.Errorf("%w: secret store %q check failed", secrets.ErrUnavailable, store)
	}
	return nil
}
