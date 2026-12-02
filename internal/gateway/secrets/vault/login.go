package vault

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/openbao/openbao/api/v2"

	"github.com/werbot/werbot/sdk/secrets"
)

// entry is one store's client and token. gate serialises logins, so
// concurrent cold fetches wait for one; mu guards the rest and is never
// held across a request.
type entry struct {
	store   secrets.Store // the config of client and token (sameLogin); holds no secret
	client  *api.Client
	gate    sync.Mutex
	mu      sync.Mutex
	token   string // "" until a login
	watcher *api.LifetimeWatcher
	closed  bool
	mounts  map[string]int // detected KV versions by mount
}

// login returns the entry's token, logging in first when it has none.
func (e *entry) login(ctx context.Context, store secrets.Store, auth secrets.Auth) (string, error) {
	e.gate.Lock()
	defer e.gate.Unlock()
	e.mu.Lock()
	tok := e.token
	e.mu.Unlock()
	if tok != "" {
		return tok, nil
	}
	path, err := loginPath(store)
	if err != nil {
		return "", err
	}
	material, _, err := auth.Login(ctx, store)
	if err != nil || material == "" {
		return "", fmt.Errorf("%w: vault login material", secrets.ErrUnavailable) // the Auth error may carry material
	}
	a, err := e.authenticate(ctx, store, path, material)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.token = a.ClientToken
	if a.Renewable && a.LeaseDuration > 0 && !e.closed {
		e.watch(a)
	}
	return e.token, nil
}

// loginPath is auth/<mount>/login of the store's method, "" for the token
// method, which has no login.
func loginPath(store secrets.Store) (string, error) {
	switch store.AuthMethod {
	case "token":
		return "", nil
	case "jwt", "kubernetes", "approle":
		if mount := cmp.Or(store.AuthConfig["mount"], store.AuthMethod); secrets.ValidMount(mount) {
			return "auth/" + mount + "/login", nil
		}
	}
	return "", fmt.Errorf("%w: vault auth config", secrets.ErrUnavailable)
}

// authenticate trades the login material for a token; the token method's
// material is the token, looked up for its TTL (Ruling G4).
func (e *entry) authenticate(ctx context.Context, store secrets.Store, path, material string) (*api.SecretAuth, error) {
	if path == "" {
		return e.lookupSelf(ctx, material)
	}
	body := map[string]any{"role": store.AuthConfig["role"], "jwt": material}
	if store.AuthMethod == "approle" {
		body = map[string]any{"role_id": store.AuthConfig["role_id"], "secret_id": material}
	}
	s, err := e.call(ctx, request{op: "login", method: http.MethodPut, path: path, body: body})
	if err != nil {
		return nil, err
	}
	if s.Auth == nil || s.Auth.ClientToken == "" {
		return nil, fmt.Errorf("%w: vault login answer", secrets.ErrUnavailable)
	}
	return s.Auth, nil
}

// lookupSelf checks tok and returns it as an auth secret with its TTL and
// renewability, the input of the watcher.
func (e *entry) lookupSelf(ctx context.Context, tok string) (*api.SecretAuth, error) {
	s, err := e.call(ctx, request{op: "lookup-self", method: http.MethodGet, path: "auth/token/lookup-self", token: tok})
	if err != nil {
		return nil, err
	}
	ttl, terr := s.TokenTTL()
	renewable, rerr := s.TokenIsRenewable()
	if errors.Join(terr, rerr) != nil {
		return nil, fmt.Errorf("%w: vault lookup-self answer", secrets.ErrUnavailable)
	}
	return &api.SecretAuth{ClientToken: tok, Renewable: renewable, LeaseDuration: int(ttl / time.Second)}, nil
}

// watch renews the token in the background; when the watcher ends (max TTL
// reached, renewal refused) the token is dropped and the next fetch logs
// in. e.mu is held.
func (e *entry) watch(a *api.SecretAuth) {
	w, err := e.client.NewLifetimeWatcher(&api.LifetimeWatcherInput{
		Secret:        &api.Secret{Auth: a},
		RenewBehavior: api.RenewBehaviorIgnoreErrors,
	})
	if err != nil {
		return // only on a nil secret; a 403 later still logs in again
	}
	e.watcher = w
	go func() {
		w.Start()
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.watcher == w {
			e.watcher, e.token = nil, ""
		}
	}()
}

// expire drops tok if it is still the entry's token.
func (e *entry) expire(tok string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.token == tok {
		e.drop()
	}
}

// close drops the token for good: a login that finishes later starts no watcher.
func (e *entry) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	e.drop()
}

// drop stops the watcher and forgets the token. e.mu is held.
func (e *entry) drop() {
	if e.watcher != nil {
		e.watcher.Stop()
	}
	e.watcher, e.token = nil, ""
}
