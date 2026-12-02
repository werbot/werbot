// Package vault is the OpenBao/Vault secrets provider: it logs in with the
// store's method (jwt, kubernetes, approle or token), keeps only the token,
// the client and detected KV versions in memory, and reads one value per
// Fetch from KV v1 or v2. It is the only package that imports the
// openbao client (depguard openbao-secrets-only).
package vault

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk/secrets"
)

// FetchTimeout bounds one Fetch or Ping: the login, the mount lookup and the read.
const FetchTimeout = 5 * time.Second

func init() { secrets.Register(New()) }

// Provider is the "vault" secrets provider. Values are never cached.
type Provider struct {
	rt      http.RoundTripper // tests: serves requests in memory instead of the network
	mu      sync.Mutex
	entries map[uuid.UUID]*entry // by store ID
}

// New returns an empty provider.
func New() *Provider { return &Provider{entries: map[uuid.UUID]*entry{}} }

// Kind is the secret_store kind the provider serves.
func (*Provider) Kind() string { return "vault" }

// Fetch returns the value ref points at. It logs in only when the store has
// no token; a 403 on the read drops the token and logs in once more, a
// second 403 is ErrNotFound.
func (p *Provider) Fetch(ctx context.Context, store secrets.Store, ref secrets.Ref, auth secrets.Auth) ([]byte, error) {
	if r, err := secrets.ParseRef(ref.String()); err != nil || r != ref || reservedMount(ref.Mount) {
		return nil, fmt.Errorf("%w: vault reference", secrets.ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	e, err := p.entry(store, auth)
	if err != nil {
		return nil, err
	}
	tok, err := e.login(ctx, store, auth)
	if err != nil {
		return nil, err
	}
	v, err := e.read(ctx, store, ref, tok)
	if errors.Is(err, errForbidden) {
		e.expire(tok)
		if tok, err = e.login(ctx, store, auth); err != nil {
			return nil, err
		}
		v, err = e.read(ctx, store, ref, tok)
	}
	return v, err
}

// Ping checks that the store answers and the token is valid: it logs in when
// there is no token and looks the token up. It reads no value.
func (p *Provider) Ping(ctx context.Context, store secrets.Store, auth secrets.Auth) error {
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	e, err := p.entry(store, auth)
	if err != nil {
		return err
	}
	tok, err := e.login(ctx, store, auth)
	if err != nil {
		return err
	}
	if _, err := e.lookupSelf(ctx, tok); err != nil {
		e.expire(tok)
		return err
	}
	return nil
}

// Forget stops the store's watcher and drops its token, client and KV versions.
func (p *Provider) Forget(storeID uuid.UUID) {
	p.mu.Lock()
	e := p.entries[storeID]
	delete(p.entries, storeID)
	p.mu.Unlock()
	if e != nil {
		e.close()
	}
}

// entry returns the store's entry, replacing it when the store's address,
// namespace, CA or login config changed.
func (p *Provider) entry(store secrets.Store, auth secrets.Auth) (*entry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.entries[store.ID]; e != nil {
		if sameLogin(e.store, store) {
			return e, nil
		}
		e.close()
		delete(p.entries, store.ID)
	}
	c, err := newClient(store, auth, p.rt)
	if err != nil {
		return nil, err
	}
	e := &entry{store: store, client: c, mounts: map[string]int{}}
	e.store.AuthConfig = maps.Clone(store.AuthConfig)
	p.entries[store.ID] = e
	return e, nil
}
