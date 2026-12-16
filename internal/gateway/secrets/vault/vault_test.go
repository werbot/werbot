package vault

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/secrets"
)

func TestRegistered(t *testing.T) {
	p, ok := secrets.Lookup("vault")
	require.True(t, ok)
	require.IsType(t, &Provider{}, p)
}

func TestLoginMethods(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store secrets.Store
		path  string
		body  map[string]any
	}{
		{"jwt", jwtStore(), "/v1/auth/jwt/login", map[string]any{"role": "gw", "jwt": material}},
		{"jwt mount", newStore("jwt", map[string]string{"role": "gw", "mount": "werbot-jwt"}), "/v1/auth/werbot-jwt/login", map[string]any{"role": "gw", "jwt": material}},
		{"kubernetes", newStore("kubernetes", map[string]string{"role": "gw"}), "/v1/auth/kubernetes/login", map[string]any{"role": "gw", "jwt": material}},
		{"approle", newStore("approle", map[string]string{"role_id": "r1"}), "/v1/auth/approle/login", map[string]any{"role_id": "r1", "secret_id": material}},
		{"token", newStore("token", nil), "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			p, _ := memProvider(f)
			v, err := p.Fetch(t.Context(), tc.store, refMain, &fakeAuth{material: material})
			require.NoError(t, err)
			require.Equal(t, secretValue, string(v))
			first := f.requests()[0]
			if tc.path == "" { // the token method has no login: it looks the token up
				require.Equal(t, 0, f.logins())
				require.Equal(t, "GET /v1/auth/token/lookup-self", first.method+" "+first.path)
				return
			}
			require.Equal(t, http.MethodPut+" "+tc.path, first.method+" "+first.path)
			require.Equal(t, tc.body, first.body)
		})
	}
}

func TestTokenReusedAcrossFetches(t *testing.T) {
	f := newFake()
	p, _ := memProvider(f)
	auth, st := &fakeAuth{material: material}, jwtStore()
	for range 3 {
		_, err := p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, auth.calls.Load())
	require.Equal(t, 1, f.logins())
	require.Equal(t, 3, f.count("GET /v1/secret/data/app/db"))
}

func TestConcurrentFetchSingleLogin(t *testing.T) {
	f := newFake()
	p, _ := memProvider(f)
	auth, st := &fakeAuth{material: material}, jwtStore()
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_, err := p.Fetch(context.Background(), st, refMain, auth)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	require.Equal(t, 1, f.logins())
	require.EqualValues(t, 1, auth.calls.Load())
}

func TestWatcherRenewsAndRelogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.lease, f.renewable, f.maxTTL = 10, true, 30*time.Second
		p, _ := memProvider(f)
		auth, st := &fakeAuth{material: material}, jwtStore()
		_, err := p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		time.Sleep(25 * time.Second)
		_, err = p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		require.GreaterOrEqual(t, f.count("PUT /v1/auth/token/renew-self"), 1)
		require.Equal(t, 1, f.logins())
		time.Sleep(10 * time.Second) // past the max TTL: the watcher is done
		_, err = p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		require.Equal(t, 2, f.logins())
		require.Equal(t, 3, f.count("GET /v1/secret/data/app/db"), "no read was refused on the way")
		p.Forget(st.ID)
	})
}

func TestTokenMethodWatcher(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ttl       int
		renewable bool
		watched   bool
	}{{"renewable", 10, true, true}, {"ttl 0", 0, true, false}, {"not renewable", 10, false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake()
				f.lease, f.renewable, f.maxTTL = tc.ttl, tc.renewable, 30*time.Second
				p, _ := memProvider(f)
				st := newStore("token", nil)
				_, err := p.Fetch(t.Context(), st, refMain, &fakeAuth{material: material})
				require.NoError(t, err)
				e := p.entries[st.ID]
				e.mu.Lock()
				watched := e.watcher != nil
				e.mu.Unlock()
				require.Equal(t, tc.watched, watched)
				time.Sleep(20 * time.Second)
				require.Equal(t, tc.watched, f.count("PUT /v1/auth/token/renew-self") > 0, "renewals through the synthetic auth secret")
				p.Forget(st.ID)
			})
		})
	}
}

func TestRevokedTokenReloginOnce(t *testing.T) {
	t.Run("relogin reads", func(t *testing.T) {
		f := newFake()
		p, _ := memProvider(f)
		auth, st := &fakeAuth{material: material}, jwtStore()
		_, err := p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		f.set(func(f *fakeVault) { delete(f.tokens, "tok-1") }) // revoked
		v, err := p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		require.Equal(t, secretValue, string(v))
		require.Equal(t, 2, f.logins())
	})
	t.Run("403 twice", func(t *testing.T) {
		f := newFake()
		f.on["GET /v1/secret/data/app/db"] = func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusForbidden, nil) }
		p, _ := memProvider(f)
		_, err := p.Fetch(t.Context(), jwtStore(), refMain, &fakeAuth{material: material})
		require.EqualError(t, err, "credential reference not found: vault read status 403")
		require.Equal(t, 2, f.logins())
		require.Equal(t, 2, f.count("GET /v1/secret/data/app/db"))
	})
}

func TestConfigChangeRelogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := newFake(), newFake()
		for _, f := range []*fakeVault{old, next} {
			f.lease, f.renewable, f.maxTTL = 10, true, time.Hour
		}
		p, rt := memProvider(old)
		rt.by["vault2.test"] = next
		auth, st := &fakeAuth{material: material}, jwtStore()
		_, err := p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		synctest.Wait() // the watcher renews once at start, then sleeps
		renewed := old.count("PUT /v1/auth/token/renew-self")
		st.Address = "http://vault2.test"
		_, err = p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		require.Equal(t, 1, next.logins())
		time.Sleep(time.Minute)
		require.Equal(t, renewed, old.count("PUT /v1/auth/token/renew-self"), "the old watcher is stopped")
		require.Positive(t, next.count("PUT /v1/auth/token/renew-self"))
		p.Forget(st.ID)
	})
}

// Every field the client and token depend on makes a new entry; the name and
// the KV mounts do not.
func TestSameLogin(t *testing.T) {
	st := jwtStore()
	same := st
	same.Name, same.KVMounts, same.AuthConfig = "renamed", map[string]int{"kv": 1}, map[string]string{"role": "gw"}
	assert.True(t, sameLogin(st, same))
	for name, change := range map[string]func(*secrets.Store){
		"address":     func(s *secrets.Store) { s.Address = "http://vault2.test" },
		"namespace":   func(s *secrets.Store) { s.Namespace = "team" },
		"ca_pem":      func(s *secrets.Store) { s.CAPEM = "pem" },
		"auth_method": func(s *secrets.Store) { s.AuthMethod = "kubernetes" },
		"auth_config": func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": "other"} },
		"auth_key":    func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": "gw", "mount": "jwt2"} },
	} {
		next := st
		change(&next)
		assert.False(t, sameLogin(st, next), name)
	}
}

func TestForgetStopsWatcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.lease, f.renewable, f.maxTTL = 10, true, time.Hour
		p, _ := memProvider(f)
		auth, st := &fakeAuth{material: material}, jwtStore()
		_, err := p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		synctest.Wait() // the watcher renews once at start, then sleeps
		renewed := f.count("PUT /v1/auth/token/renew-self")
		p.Forget(st.ID)
		time.Sleep(time.Minute)
		require.Equal(t, renewed, f.count("PUT /v1/auth/token/renew-self"), "the watcher is stopped")
		require.Empty(t, p.entries)
		_, err = p.Fetch(t.Context(), st, refMain, auth)
		require.NoError(t, err)
		require.Equal(t, 2, f.logins())
		p.Forget(st.ID)
	})
}

func TestPing(t *testing.T) {
	f := newFake()
	p, rt := memProvider(f)
	st := jwtStore()
	require.NoError(t, p.Ping(t.Context(), st, &fakeAuth{material: material}))
	require.Equal(t, 1, f.logins())
	require.Equal(t, 1, f.count("GET /v1/auth/token/lookup-self"))
	require.Zero(t, f.count("GET /v1/secret/data/app/db"), "Ping reads no value")

	delete(rt.by, "vault.test") // Vault is down
	err := p.Ping(t.Context(), st, &fakeAuth{material: material})
	require.ErrorIs(t, err, secrets.ErrUnavailable)
}

// TestFetchRefusesOtherScheme: a reference of another registered scheme
// never reaches Vault, even though it round-trips (Ruling C4).
func TestFetchRefusesOtherScheme(t *testing.T) {
	p, _ := memProvider(newFake())
	_, err := p.Fetch(t.Context(), jwtStore(), refMain, &fakeAuth{material: material})
	require.NoError(t, err, "control: a vault reference is read")

	p, rt := memProvider(newFake())
	ref, err := secrets.ParseRef("other://main/secret/app/db#password")
	require.NoError(t, err)
	_, err = p.Fetch(t.Context(), jwtStore(), ref, &fakeAuth{material: material})
	require.ErrorIs(t, err, secrets.ErrNotFound)
	require.Empty(t, rt.hosts, "no request for a reference of another scheme")
}
