// Package secrets resolves credential references on the gateway: it keeps
// the secret stores of the pool's snapshot, hands the registered provider of
// each store's kind one login source per gateway, gates licensed kinds, and
// reports every fetch for the secret.fetch audit. Values are never cached.
package secrets

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// maxValue caps a resolved value, as SetCredentialRequest.value caps a stored one.
const maxValue = 65536

// Control asks the server for the login material of a store offered to the
// gateway's pool. The material is a secret: never log it or wrap it into errors.
type Control interface {
	IssueWorkloadJWT(ctx context.Context, storeID uuid.UUID) (jwt string, expiresAt time.Time, err error)
	GetSecretStoreAuth(ctx context.Context, storeID uuid.UUID) (string, error)
	IssueWorkloadCert(ctx context.Context, storeID uuid.UUID, csrDER []byte) (certPEM []byte, expiresAt time.Time, err error)
}

// Fetch is one resolved reference, without the value, for the secret.fetch
// audit (gatewayv1.SecretFetch) and end.json. Error is "" for a fetched value,
// else the refusal text. Store is "" only for a reference that does not parse.
// Mount and Version are of vault references, VersionID of other schemes;
// Refetch marks a value read again after the target refused one.
type Fetch struct {
	Store     string `json:"store"`
	Mount     string `json:"mount"`
	Path      string `json:"path"`
	Version   int    `json:"version,omitempty"`
	VersionID string `json:"version_id,omitempty"`
	Refetch   bool   `json:"refetch,omitempty"`
	Error     string `json:"error,omitempty"`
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
	license             func(sdk.Feature) sdk.Grant
	log                 *slog.Logger
	ok, unavail, absent *metrics.Counter
	refetched           map[string]*metrics.Counter // by result: new, same, error

	mu        sync.RWMutex
	stores    map[string]secrets.Store // by name
	ids       map[uuid.UUID]struct{}   // ids of stores
	resources map[uuid.UUID][]string   // resource -> store names, ascending
}

// New returns a resolver without stores. Providers dial store addresses
// through dial (the gateway's guarded dialer); podToken allows the kubernetes
// method to read the pod's service account token. license grants the
// feature of a licensed kind (nil grants nothing); log gets the refusals an
// operator fixes (nil: none).
func New(ctl Control, dial func(ctx context.Context, network, addr string) (net.Conn, error), podToken bool,
	reg *metrics.Registry, license func(sdk.Feature) sdk.Grant, log *slog.Logger) *Resolver {
	if dial == nil {
		panic("secrets: nil dial")
	}
	if license == nil {
		license = func(sdk.Feature) sdk.Grant { return sdk.Grant{} }
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	const help = "Credential reference fetches by result."
	const name = "werbot_gateway_secret_fetches_total"
	const refetchHelp = "Credential references read again after the target refused the value, by result."
	const refetchName = "werbot_gateway_secret_refetches_total"
	return &Resolver{
		auth:    &hostAuth{ctl: ctl, dial: dial, podToken: podToken},
		license: license,
		log:     log,
		ok:      reg.Counter(name, help, "result", "ok"),
		unavail: reg.Counter(name, help, "result", "unavailable"),
		absent:  reg.Counter(name, help, "result", "not_found"),
		refetched: map[string]*metrics.Counter{
			"new":   reg.Counter(refetchName, refetchHelp, "result", "new"),
			"same":  reg.Counter(refetchName, refetchHelp, "result", "same"),
			"error": reg.Counter(refetchName, refetchHelp, "result", "error"),
		},
	}
}

// Update replaces the stores with those of a snapshot. A store that left the
// snapshot (by id: a rename keeps the token) is forgotten by its provider
// (token and client dropped) and loses its workload certificate. A store
// whose id does not parse is left out.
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
			r.forget(st)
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
		r.forget(st)
	}
}

// forget drops what the provider of st keeps for it, if it keeps anything,
// and the workload certificate of st.
func (r *Resolver) forget(st secrets.Store) {
	r.auth.certs.drop(st.ID)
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
// value, under the licence gate of a read. A provider without Ping passes. Every failure wraps
// secrets.ErrUnavailable, whatever the provider returned.
func (r *Resolver) Ping(ctx context.Context, store string) error {
	st, p, err := r.provider(store, secrets.ErrUnavailable)
	if err == nil {
		err = r.licensed(st, p)
	}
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
